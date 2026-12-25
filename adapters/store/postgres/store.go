// Package postgres is the CMI's database (ADR-0001 D7, D8): a pool that refuses roles able to
// bypass row-level security, embedded migrations, tenant-bound transactions, and the repositories
// of sources, memory records, knowledge documents and context packages.
package postgres

import (
	"log/slog"
	"sync"
	"sync/atomic"

	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"idp-cmi/internal/embedding"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"idp-cmi/migrations"
)

// AppRole is the NOLOGIN group role the service's login role must belong to.
const AppRole = "idp_cmi_app"

// Error is a store failure callers can map to a response: a stable code and a safe message.
type Error struct {
	Code    string // NOT_FOUND, CONFLICT, FORBIDDEN, INVALID, GONE
	Message string
}

// Error implements error.
func (e *Error) Error() string { return e.Code + ": " + e.Message }

func fail(code, format string, a ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

// Store is the HOST database.
type Store struct {
	// ImportLimits bound the imports in flight (D81).
	ImportLimits ImportLimits
	Pool         *pgxpool.Pool
	Now          func() time.Time   // injectable clock (tests)
	Embedder     embedding.Embedder // optional second retriever (D11); nil = lexical only
	Log          *slog.Logger       // optional
	Originals    OriginalStore      // knowledge-document files; nil = originals are not accepted
	// TempDir is where a download is verified before it is sent (a writable directory when the root file system is read-only; "" = the OS temp directory).
	TempDir string
	// OnEmbedFailure, when set, is told of every embedding failure of a chunk: "permanent" (the text was refused), "transient" or "refused" (the endpoint answered 4xx that is not an input error: a credential or configuration problem).
	OnEmbedFailure func(kind string)
	// ClaimLease is how long a projection pass owns the events it claimed (D80); zero means DefaultClaimLease. It must cover one embedding pass.
	ClaimLease time.Duration
	// ProjectionGrace is how long a waiting projection event keeps its row from the backfill (D93); zero means DefaultProjectionGrace, negative
	// switches the rule off (tests that run the backfill alone on rows that were just written).
	ProjectionGrace time.Duration
	// MaxMemoryTokens is the token budget of a memory text sent to the embedder (D83); zero means cmi.DefaultMaxMemoryTokens.
	MaxMemoryTokens int
	// WriteEmbedTimeout is how long the caller of a memory write waits for its vector after the commit (D101); zero means DefaultWriteEmbedTimeout.
	WriteEmbedTimeout time.Duration
	writeEmbeds       atomic.Int32 // the memory writes that are being embedded now
	// OnProbeFailure is called when the probe text is refused: the endpoint is failing, or the probe text is refused by its configuration (D92).
	OnProbeFailure func()
	// holdUntil (unix nanoseconds) is the end of a Retry-After the endpoint asked for with a 429 (D92): no pass makes a request before it.
	holdUntil     atomic.Int64
	ReapBatchSize int                // how many pending versions one ReapPending takes at most (0: ReapBatch); the tests lower it
	Knowledge     KnowledgeSettings  // the operator's knowledge-base settings (config file section knowledge)
	Conversion    ConversionSettings // the conversion of originals into text (D61 to D70)
	// OnChunkContents, when set, runs before a read fetches the text of chunks: the tests change the document there, as a
	// conversion that commits between the two statements of a read would (D77).
	OnChunkContents func()

	// RetryBackoff is how long a failed erasure waits before its next attempt, times the attempts made so far (zero = no wait; D82).
	RetryBackoff time.Duration

	// ErasureLease is how long a worker owns the erasure it claimed before another may take it over (zero = 10 minutes; D82).
	ErasureLease time.Duration

	vec vectorState

	warnMu sync.Mutex
	warned map[string]time.Time // when this process last warned that an erasure waits for the object store (D54)
}

// Open connects as the service role and verifies that RLS applies to it.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	guardDial(&cfg.ConnConfig.Config) // a peer that vanished is noticed in seconds, not when TCP gives up
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var super, bypass bool
	err = pool.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("database unreachable or role unknown: %w", err)
	}
	if super || bypass {
		pool.Close()
		return nil, errors.New("refusing to run as a superuser or BYPASSRLS role: row-level security would not apply; connect as a member of " + AppRole)
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		pool.Close()
		return nil, fmt.Errorf("schema not migrated (run idp-cmi migrate): %w", err)
	}
	if want := latest(); version != want {
		pool.Close()
		return nil, fmt.Errorf("schema at version %d, binary needs %d (run idp-cmi migrate)", version, want)
	}
	return &Store{Pool: pool, Now: time.Now, Knowledge: DefaultKnowledgeSettings(), Conversion: DefaultConversionSettings()}, nil
}

// Close releases the pool.
func (s *Store) Close() { s.Pool.Close() }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

type migration struct {
	version int
	name    string
	sql     string
}

func load() []migration {
	entries, _ := fs.ReadDir(migrations.FS, ".")
	var out []migration
	for _, e := range entries {
		var v int
		if _, err := fmt.Sscanf(e.Name(), "%04d_", &v); err != nil || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, _ := migrations.FS.ReadFile(e.Name())
		out = append(out, migration{v, e.Name(), string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out
}

func latest() int {
	m := load()
	if len(m) == 0 {
		return 0
	}
	return m[len(m)-1].version
}

// missingMigrations names the known migrations that have not run although a later one has. Migrate starts after the newest one
// that ran, so it would pass over them without a word.
func missingMigrations(applied []int, known []migration) []string {
	newest := 0
	for _, v := range applied {
		newest = max(newest, v)
	}
	var missing []string
	for _, m := range known {
		if m.version < newest && !slices.Contains(applied, m.version) {
			missing = append(missing, m.name)
		}
	}
	return missing
}

// Migrate applies pending migrations as the schema owner, one transaction each, serialized by an
// advisory lock. A database that misses an earlier migration is refused and nothing is run: a later one
// may have changed what the missing one was written for, so a person decides (ADR-0001 D103).
func Migrate(ctx context.Context, ownerURL string) (applied []string, err error) {
	return MigrateUpTo(ctx, ownerURL, 0)
}

// MigrateUpTo is Migrate stopped after migration number maxVersion (0 = all). The tests use it to build a
// database as an earlier release left it, with data in it, and then upgrade that database.
func MigrateUpTo(ctx context.Context, ownerURL string, maxVersion int) (applied []string, err error) {
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(72094)`); err != nil {
		return nil, err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock(72094)`)
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	var current int
	var ran []int
	if err := conn.QueryRow(ctx, `SELECT coalesce(max(version), 0), array_agg(version) FROM schema_migrations`).Scan(&current, &ran); err != nil {
		return nil, err
	}
	known := load()
	if missing := missingMigrations(ran, known); len(missing) > 0 {
		return nil, fmt.Errorf("migrations missing from the database although later ones ran: %s (nothing was applied)", strings.Join(missing, ", "))
	}
	for _, m := range known {
		if m.version <= current {
			continue
		}
		if maxVersion > 0 && m.version > maxVersion {
			return applied, nil // a partial upgrade stops before the optional pgvector setup too
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return applied, err
		}
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			_ = tx.Rollback(ctx)
			return applied, fmt.Errorf("%s: %w", m.name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, m.version, m.name); err != nil {
			_ = tx.Rollback(ctx)
			return applied, err
		}
		if _, err := tx.Exec(ctx, `GRANT SELECT ON schema_migrations TO `+AppRole); err != nil {
			_ = tx.Rollback(ctx)
			return applied, err
		}
		if err := tx.Commit(ctx); err != nil {
			return applied, err
		}
		applied = append(applied, m.name)
	}
	if err := ensureVectors(ctx, conn); err != nil { // optional and idempotent: the extension may arrive after the migrations ran
		return applied, fmt.Errorf("pgvector setup: %w", err)
	}
	return applied, nil
}

// InTenant runs fn in a transaction whose row-level security is bound to tenantID.
func (s *Store) InTenant(ctx context.Context, tenantID string, fn func(tx pgx.Tx) error) error {
	return s.inTenant(ctx, pgx.TxOptions{}, tenantID, fn)
}

func (s *Store) inTenant(ctx context.Context, opts pgx.TxOptions, tenantID string, fn func(tx pgx.Tx) error) error {
	if tenantID == "" {
		return fail("FORBIDDEN", "tenant required")
	}
	return pgx.BeginTxFunc(ctx, s.Pool, opts, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
			return err
		}
		return fn(tx)
	})
}

// SeedTenant creates (or finds) a tenant as the schema owner.
func SeedTenant(ctx context.Context, ownerURL, id, slug string) (string, error) {
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	if id == "" {
		id = NewUUID()
	}
	var out string
	err = conn.QueryRow(ctx, `INSERT INTO tenants (id, slug) VALUES ($1, $2) ON CONFLICT (slug) DO UPDATE SET slug = EXCLUDED.slug RETURNING id::text`, id, slug).Scan(&out)
	return out, err
}

var identRE = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

// EnsureLogin creates or updates a login role that is a member of idp_cmi_app (owner connection).
func EnsureLogin(ctx context.Context, ownerURL, user, password string) error {
	if !identRE.MatchString(user) {
		return errors.New("invalid role name")
	}
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, user).Scan(&exists); err != nil {
		return err
	}
	verb := "CREATE"
	if exists {
		verb = "ALTER"
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`%s ROLE %s LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD '%s'`, verb, user, strings.ReplaceAll(password, "'", "''"))); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, fmt.Sprintf(`GRANT %s TO %s`, AppRole, user))
	return err
}

// NewUUID returns a random UUID v4 string.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsUUID reports whether s looks like a UUID.
func IsUUID(s string) bool { return uuidRE.MatchString(strings.ToLower(s)) }

// AuditEvent records one event on its own (a read has no transaction of a change to join).
func (s *Store) AuditEvent(ctx context.Context, tenant, subject, action, resource string, detail any) error {
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error { return Audit(ctx, tx, tenant, subject, action, resource, detail) })
}

// Audit records an administrative action in the current tenant transaction, so the change and
// its record commit together. The service role can only insert audit rows.
func Audit(ctx context.Context, tx pgx.Tx, tenantID, subject, action, resource string, detail any) error {
	var d []byte
	if detail != nil {
		var err error
		if d, err = json.Marshal(detail); err != nil {
			return err
		}
	}
	var res any
	if resource != "" {
		res = resource
	}
	_, err := tx.Exec(ctx, `INSERT INTO audit_events (tenant_id, subject, action, resource_id, detail) VALUES ($1, $2, $3, $4, $5)`,
		tenantID, subject, action, res, d)
	return err
}

// AuditEvent is one administrative action.
type AuditEvent struct {
	ID         int64           `json:"id"`
	At         time.Time       `json:"at"`
	Subject    string          `json:"subject"`
	Action     string          `json:"action"`
	ResourceID *string         `json:"resourceId"`
	Detail     json.RawMessage `json:"detail"`
}

// ListAudit returns the most recent audit events of the tenant.
func (s *Store) ListAudit(ctx context.Context, tenant string, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	out := []AuditEvent{}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, at, subject, action, resource_id, detail FROM audit_events ORDER BY id DESC LIMIT $1`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e AuditEvent
			if err := rows.Scan(&e.ID, &e.At, &e.Subject, &e.Action, &e.ResourceID, &e.Detail); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// isNotFound tells "there is no such row" from a query that failed.
func isNotFound(err error) bool {
	var se *Error
	return errors.As(err, &se) && se.Code == "NOT_FOUND"
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// constraintOf names the violated constraint of a unique violation ("" otherwise).
func constraintOf(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.ConstraintName
	}
	return ""
}

// errRetry asks the caller to run the transaction again: a concurrent transaction created the row
// this one was about to create, and the second attempt will find it.
var errRetry = errors.New("retry transaction")

func isRLSViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// warnWaiting warns that an erasure could not finish because the object store is away, and how long it has been waiting: at most once
// a minute for each erasure from this process. Whether an erasure waits, and since when, is in the database (WaitingErasures); this
// map only spaces out the log lines, so an entry older than a minute says nothing and is dropped.
func (s *Store) warnWaiting(id string, since time.Time, cause error) {
	now := time.Now()
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	for k, at := range s.warned {
		if now.Sub(at) >= time.Minute {
			delete(s.warned, k)
		}
	}
	if _, recent := s.warned[id]; recent {
		return
	}
	if s.warned == nil {
		s.warned = map[string]time.Time{}
	}
	s.warned[id] = now
	if s.Log != nil {
		s.Log.Warn("an erasure is waiting for the object store", "erasure", id, "waiting", now.Sub(since).Round(time.Second).String(), "cause", cause)
	}
}

// WaitingErasures is how many erasures of all tenants are held up by the object store being away, and for how many seconds the longest
// has been. It is read from the database (the mark purgeOne leaves with the failed domain, storedDomain), so every process gives the
// same answer, whichever of them tried last; n is negative when the database did not answer.
func (s *Store) WaitingErasures(ctx context.Context) (n int, oldestSeconds float64) {
	tenants, err := s.ListTenants(ctx)
	if err != nil {
		return -1, 0
	}
	// erasures has only the tenant's own policy, so each tenant is bound in turn; one batch, so the round trips do not grow with them
	b := &pgx.Batch{}
	for _, t := range tenants {
		b.Queue(`SELECT set_config('app.tenant_id', $1, true)`, t)
		b.Queue(`SELECT count(*), coalesce(extract(epoch FROM now() - min(since)), 0)::float8 FROM (
			SELECT (SELECT min((d.value ->> 'waitingSince')::timestamptz) FROM jsonb_each(domains) d) AS since
			FROM erasures WHERE status IN ('pending', 'running')) w WHERE since IS NOT NULL`).QueryRow(func(row pgx.Row) error {
			var k int
			var age float64
			if err := row.Scan(&k, &age); err != nil {
				return err
			}
			n, oldestSeconds = n+k, max(oldestSeconds, age)
			return nil
		})
	}
	if err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error { return tx.SendBatch(ctx, b).Close() }); err != nil {
		return -1, 0
	}
	return n, oldestSeconds
}
