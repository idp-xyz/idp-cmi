package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/blob"
	"idp-cmi/internal/cmi"
	"idp-cmi/internal/kbzip"
)

// The import of an archive (KB5, ADR-0001 D81). A request stores the zip in the object store and a job row; a worker (ImportWorker)
// expands it entry by entry, each entry through exactly the calls of a normal upload - CreateMemberDocument (a new version that
// awaits its original, or with its own text for Markdown and plain text), then PutOriginalOrDuplicate (the original, the dedupe, the
// quota, the conversion) - with the rights the requester had when the request was made. The entries are recorded as they finish, so
// the job can be looked at while it runs and picked up again after a restart.

// ImportZipLimit is the largest archive that is accepted: it has to be kept in the object store and read into memory to be expanded. It
// is the largest a tenant can send through its half of the default import gate (256 MiB) and the largest a job can take from the default
// worker budget (512 MiB: 2 x 128 + 100), so the limit that is advertised is one that can be reached.
const ImportZipLimit = 128 << 20

const (
	importMaxAttempts = 3
	importKeyPrefix   = "kb-import/"
)

// ImportDefaults are the metadata every entry of an import gets unless it says otherwise (there is nothing in an archive to say it).
type ImportDefaults struct {
	DocType     string       `json:"docType,omitempty"`
	ValidFrom   time.Time    `json:"validFrom,omitzero"`
	Owner       string       `json:"owner,omitempty"`
	ReviewDue   time.Time    `json:"reviewDue,omitzero"`
	Entities    []cmi.Entity `json:"entities,omitempty"`
	Sensitivity string       `json:"sensitivity,omitempty"`
}

// importVisibility is the part of a caller's view that a job keeps: the job runs later with the rights of the request.
type importVisibility struct {
	Subject        string   `json:"subject"`
	Roles          []string `json:"roles"`
	Ceiling        string   `json:"ceiling"`
	ExcludeSources []string `json:"excludeSources,omitempty"`
	Client         string   `json:"client,omitempty"`
	Actor          string   `json:"actor,omitempty"`
	MayNameMembers bool     `json:"mayNameMembers,omitempty"`
}

func (iv importVisibility) view() Visibility {
	return Visibility{Subject: iv.Subject, Roles: iv.Roles, Ceiling: iv.Ceiling, ExcludeSources: iv.ExcludeSources, Client: iv.Client, Actor: iv.Actor, MayNameMembers: iv.MayNameMembers}
}

// CleanImportPrefix checks the path prefix of an import: relative, no .. component, no backslash. "" is no prefix.
func CleanImportPrefix(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", errors.New("pathPrefix must be relative")
	}
	clean, err := kbzip.CleanPath(strings.TrimRight(p, "/"))
	if err != nil {
		return "", fmt.Errorf("pathPrefix: %w", err)
	}
	return clean, nil
}

// importBase finds the base an import goes into and the caller's right to write it, inside tx: "me" is the caller's own personal base
// (created on first use, with the first user source of the tenant), any other name a registered base. An enterprise base is written by
// an administrator only (the agreement of KB5; a manager who is not an administrator uploads file by file); a unit base by its managers;
// another member's personal base is not found, for everyone. It returns the base and its source's name.
func (s *Store) importBase(ctx context.Context, tx pgx.Tx, tenant string, v Visibility, name string) (b *baseRow, source string, err error) {
	if name == cmi.PersonalAlias {
		b, err = loadPersonalBase(ctx, tx, v.Subject, false)
		if errors.Is(err, pgx.ErrNoRows) {
			var src *cmi.Source
			row := tx.QueryRow(ctx, `SELECT `+sourceCols+` FROM sources WHERE kind = 'user' ORDER BY name LIMIT 1`)
			if src, err = scanSource(row); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, "", fail("INVALID", "no user source is registered: a personal knowledge base needs one")
				}
				return nil, "", err
			}
			b, err = ensurePersonalBase(ctx, tx, tenant, src, v.Subject)
		}
		if err != nil {
			return nil, "", err
		}
	} else {
		if b, err = loadBase(ctx, tx, name, false); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, "", fail("NOT_FOUND", "knowledge base %s is not registered", name)
			}
			return nil, "", err
		}
		if b.ScopeKind == cmi.ScopeTenant && !isAdmin(v.Roles) {
			// a base that every member of the tenant may read is not "not found" to them: they may not import into it
			return nil, "", fail("FORBIDDEN", "only an administrator imports an archive into an enterprise knowledge base")
		}
	}
	if err := b.canWrite(ctx, tx, v, true); err != nil {
		return nil, "", err
	}
	if err := tx.QueryRow(ctx, `SELECT name FROM sources WHERE id = $1`, b.SourceID).Scan(&source); err != nil {
		return nil, "", err
	}
	return b, source, nil
}

// CheckImport is the permission check of an import request, run before the body is read. It says which source the entries will have and
// the sensitivity they get when the request names none: what the PDP is asked about.
func (s *Store) CheckImport(ctx context.Context, tenant string, v Visibility, base string, size int64) (source, sensitivity string, err error) {
	if s.Originals == nil {
		return "", "", fail("NOT_CONFIGURED", "no original store is configured")
	}
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		b, src, err := s.importBase(ctx, tx, tenant, v, base)
		if err != nil {
			return err
		}
		source, sensitivity = src, b.DefaultSensitivity
		// the limits are answered here, before a byte of the body is read; CreateImport decides them again under the tenant's lock
		return s.checkImportLimits(ctx, tx, v, size)
	})
	return source, sensitivity, err
}

// ImportLimits are the limits of imports in flight (zero values are the defaults).
type ImportLimits struct {
	PerRequester, PerTenant int
	StagingBytes            int64
}

// checkImportLimits refuses a request that would pass the limits: the requester's and the tenant's imports waiting or running, and the
// bytes of archives waiting for the tenant.
func (s *Store) checkImportLimits(ctx context.Context, tx pgx.Tx, v Visibility, size int64) error {
	var mine, all int
	var staged int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE requested_by = $1), count(*), coalesce(sum(zip_bytes), 0) FROM knowledge_imports WHERE state IN ('uploading', 'queued', 'running')`, v.Subject).Scan(&mine, &all, &staged); err != nil {
		return err
	}
	switch {
	case mine >= s.ImportLimits.requester():
		return fail("IMPORT_LIMIT", "at most %d imports of yours may be waiting or running; wait for one to finish", s.ImportLimits.requester())
	case all >= s.ImportLimits.tenant():
		return fail("IMPORT_LIMIT", "this tenant has %d imports waiting or running, the most it may have; try again later", s.ImportLimits.tenant())
	case size > 0 && staged+size > s.ImportLimits.staging():
		return fail("IMPORT_LIMIT", "the archives waiting for this tenant would hold more than %d bytes; try again later", s.ImportLimits.staging())
	}
	return nil
}

// DefaultImportLimits: at most this many imports queued or running for one requester, for one tenant, and this many bytes of archives
// waiting for one tenant (the staging cap).
const (
	DefaultImportsPerRequester = 3
	DefaultImportsPerTenant    = 10
	DefaultImportStagingBytes  = 1 << 30
)

func (l ImportLimits) requester() int {
	if l.PerRequester <= 0 {
		return DefaultImportsPerRequester
	}
	return l.PerRequester
}

func (l ImportLimits) tenant() int {
	if l.PerTenant <= 0 {
		return DefaultImportsPerTenant
	}
	return l.PerTenant
}

func (l ImportLimits) staging() int64 {
	if l.StagingBytes <= 0 {
		return DefaultImportStagingBytes
	}
	return l.StagingBytes
}

// CreateImport queues the job. The row comes first, in the state uploading and under the limits (per requester, per tenant, the
// staging cap), then the archive is put in the object store, then the job is queued: a crash in between leaves a row that the sweeper
// ends and an object it deletes, never an object nobody knows of. The permission is decided again here, with the base found.
func (s *Store) CreateImport(ctx context.Context, tenant string, v Visibility, base, prefix string, def ImportDefaults, archive []byte) (string, error) {
	if s.Originals == nil {
		return "", fail("NOT_CONFIGURED", "no original store is configured")
	}
	if len(archive) == 0 {
		return "", fail("INVALID", "the body is empty: send a zip archive")
	}
	prefix, err := CleanImportPrefix(prefix)
	if err != nil {
		return "", fail("INVALID", "%s", err)
	}
	if def.Sensitivity != "" && !cmi.ValidSensitivity(def.Sensitivity) {
		return "", fail("INVALID", "sensitivity must be public, internal, confidential or restricted")
	}
	if def.DocType != "" || def.Owner != "" || len(def.Entities) > 0 {
		probe := cmi.Document{Source: "x", URI: "kb://x/x", Title: "x", Sensitivity: cmi.SensitivityInternal, DocType: def.DocType, Owner: def.Owner, Entities: def.Entities}
		if err := cmi.ValidateDocument(&probe, "x"); err != nil {
			return "", fail("INVALID", "%s", err)
		}
	}
	id := NewUUID()
	vis, _ := json.Marshal(importVisibility{Subject: v.Subject, Roles: rolesOrEmpty(v.Roles), Ceiling: v.Ceiling, ExcludeSources: v.ExcludeSources, Client: v.Client, Actor: v.Actor, MayNameMembers: v.MayNameMembers})
	defs, _ := json.Marshal(def)
	var key, baseName string
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		b, _, err := s.importBase(ctx, tx, tenant, v, base)
		if err != nil {
			return err
		}
		baseName = b.Name
		if b.ScopeKind == cmi.ScopeSubject { // D82
			if err := barSubject(ctx, tx, b.ScopeID); err != nil {
				return err
			}
		}
		var dbTenant string
		if err := tx.QueryRow(ctx, `SELECT current_tenant()::text`).Scan(&dbTenant); err != nil {
			return err
		}
		// one request at a time per tenant decides the limits, so that a burst cannot pass them all
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "kb-import/"+dbTenant); err != nil {
			return err
		}
		if err := s.checkImportLimits(ctx, tx, v, int64(len(archive))); err != nil {
			return err
		}
		key = importKeyPrefix + dbTenant + "/" + id
		_, err = tx.Exec(ctx, `INSERT INTO knowledge_imports (id, tenant_id, knowledge_base, path_prefix, defaults, visibility, requested_by, state, zip_key, zip_bytes)
			VALUES ($1, current_tenant(), $2, $3, $4, $5, $6, 'uploading', $7, $8)`, id, baseName, prefix, defs, vis, v.Subject, key, len(archive))
		return err
	})
	if err != nil {
		return "", err
	}
	abandon := func() {
		_ = s.InTenant(context.WithoutCancel(ctx), tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'failed', error = 'the archive could not be stored', finished_at = now(), updated_at = now() WHERE id = $1 AND state = 'uploading'`, id)
			return err
		})
		s.deleteArchiveOf(context.WithoutCancel(ctx), tenant, id, key)
	}
	if err := s.Originals.Put(ctx, key, archive); err != nil {
		abandon()
		return "", unavailable(err)
	}
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'queued', updated_at = now() WHERE id = $1 AND state = 'uploading'`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fail("CONFLICT", "the import was ended before its archive was stored")
		}
		return Audit(ctx, tx, tenant, v.Subject, "knowledge.import.create", id, map[string]any{"base": baseName, "bytes": len(archive)})
	})
	if err != nil {
		abandon()
		return "", err
	}
	return id, nil
}

// deleteArchiveOf deletes an import's archive from the store and, only after that has worked, clears the key in the row: a delete that
// fails leaves the key where the sweeper will find it.
func (s *Store) deleteArchiveOf(ctx context.Context, tenant, id, key string) {
	if key == "" || s.Originals == nil {
		return
	}
	if err := s.Originals.Delete(ctx, key); err != nil {
		if s.Log != nil {
			s.Log.Error("the archive of an import could not be deleted; the sweeper will try again", "key", key, "error", err)
		}
		return
	}
	_ = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_imports SET zip_key = NULL WHERE id = $1`, id)
		return err
	})
}

// ImportPage says which part of an import to return and who asks for it: entries from the cursor (the place of the first one), at most Limit of them (default 100,
// at most 1000), and the member whose import an administrator names (D53).
type ImportPage struct {
	After   int
	Limit   int
	Subject string
}

// MaxImportPage is the most entries a page of an import holds.
const MaxImportPage = 1000

// GetImport returns an import with the entries finished so far, a page of them. The one who asked for it sees it. An administrator sees
// another's import into an enterprise or unit base, and another member's import into a personal base only when naming that member (and
// may name members): that read is audited as knowledge.read_other (D53). For anyone else it is not there.
func (s *Store) GetImport(ctx context.Context, tenant, id string, v Visibility, pg ImportPage) (*cmi.Import, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "import not found")
	}
	if pg.Limit <= 0 {
		pg.Limit = 100
	}
	pg.Limit = min(pg.Limit, MaxImportPage)
	var out *cmi.Import
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var state, errText, by, kind, baseID string
		err := tx.QueryRow(ctx, `SELECT j.state, j.error, j.requested_by, coalesce(kb.scope_kind, ''), coalesce(kb.id::text, '') FROM knowledge_imports j LEFT JOIN knowledge_bases kb ON kb.name = j.knowledge_base WHERE j.id = $1`, id).Scan(&state, &errText, &by, &kind, &baseID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail("NOT_FOUND", "import not found")
		}
		if err != nil {
			return err
		}
		if by != v.Subject {
			switch {
			case !isAdmin(v.Roles):
				return fail("NOT_FOUND", "import not found")
			case kind == cmi.ScopeSubject:
				if !v.MayNameMembers || pg.Subject != by {
					return fail("NOT_FOUND", "import not found")
				}
				if err := Audit(ctx, tx, tenant, v.Subject, "knowledge.read_other", baseID, map[string]any{"via": "import", "subject": by, "import": id, "client": v.Client, "actor": v.Actor}); err != nil {
					return err
				}
			}
		}
		out = &cmi.Import{ID: id, Status: cmi.ImportRunning, Entries: []cmi.ImportEntry{}, Error: errText}
		if state == "done" || state == "failed" {
			out.Status = state
		}
		if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE state = 'imported'), count(*) FILTER (WHERE state = 'duplicate'), count(*) FILTER (WHERE state = 'error')
			FROM knowledge_import_entries WHERE import_id = $1 AND state <> 'running'`, id).Scan(&out.Counts.Total, &out.Counts.Imported, &out.Counts.Duplicates, &out.Counts.Errors); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT seq, path, uri, coalesce(document_id::text, ''), coalesce(duplicate_of_id::text, ''), duplicate_of_uri, error
			FROM knowledge_import_entries WHERE import_id = $1 AND state <> 'running' AND seq >= $2 ORDER BY seq LIMIT $3`, id, pg.After, pg.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		last := 0
		for rows.Next() {
			var e cmi.ImportEntry
			var seq int
			var docID, dupID, dupURI string
			if err := rows.Scan(&seq, &e.Path, &e.URI, &docID, &dupID, &dupURI, &e.Error); err != nil {
				return err
			}
			if len(out.Entries) == pg.Limit { // one more than the page: there is a next page
				out.Next = strconv.Itoa(last + 1) // the cursor is the place of the next entry
				break
			}
			last = seq
			e.DocumentID = docID
			if dupID != "" {
				e.DuplicateOf = &cmi.DuplicateOf{DocumentID: dupID, URI: dupURI}
			}
			out.Entries = append(out.Entries, e)
		}
		return rows.Err()
	})
	return out, err
}

// ---- the worker ------------------------------------------------------------------------------------------------------------

// ImportWorker expands the queued archives.
type ImportWorker struct {
	Store *Store
	Owner string        // names this worker in the lease
	Lease time.Duration // how long a worker holds a job before another may take it (default 5 minutes); renewed after every entry
	// Limits of an archive (zero values are the agreement's: 1000 entries, 1 GiB expanded).
	Limits kbzip.Limits
	Log    *slog.Logger
	// Interval is the pause of Run between polls when there was nothing to do (default 2 seconds).
	Interval time.Duration
	// AfterEntry, for tests, runs after an entry has been recorded with the number of entries finished; false stops the job as a crash
	// would (the lease stays).
	AfterEntry func(importID string, done int) bool
	// BeforeEntry, for tests, runs before an entry is worked.
	BeforeEntry func(importID string, seq int)
	// BeforeCreate, for tests, runs before the version of an entry is made.
	BeforeCreate func(importID string, seq int)
	// BeforePut, for tests, runs after an entry's version is made and before its original is stored.
	BeforePut func(importID string, seq int)
	// MaxWall is the longest a job may run in all, from its first claim (default 2 hours and 30 seconds for each entry, at most 6 hours).
	MaxWall time.Duration
	// Budget holds the memory of the archive and the entries being worked (nil = not held).
	Budget *ByteBudget
}

// ByteBudget is a byte semaphore: the memory the import worker holds for an archive and the entries it is working is taken from it
// first and given back after, separate from the budget of the uploads of originals.
type ByteBudget struct {
	mu          sync.Mutex
	left, total int64
}

// NewByteBudget makes a budget of n bytes.
func NewByteBudget(n int64) *ByteBudget { return &ByteBudget{left: n, total: n} }

// TryTake takes n bytes when there are that many.
func (b *ByteBudget) TryTake(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.left {
		return false
	}
	b.left -= n
	return true
}

// Give returns n bytes.
func (b *ByteBudget) Give(n int64) {
	b.mu.Lock()
	b.left += n
	b.mu.Unlock()
}

// DefaultImportMemory is the budget of a worker that is not given one: 512 MiB. A job holds twice its archive (measured: a 250 MiB
// archive adds about 500 MiB to the heap: the archive, the entry being worked, the buffers the store and the garbage collector leave) and
// a constant for the entry in hand and the directory, so the largest archive the default takes is (512 - 100) / 2 = 206 MiB.
const DefaultImportMemory = 512 << 20

// entryHold is what a job holds besides twice its archive: one entry of at most 50 MiB and the copy the store makes of it in transit,
// and the records of the directory (at most MaxDirectoryBytes).
const entryHold = 100 << 20

// jobHold is what a job of an archive of this size takes from the budget.
func jobHold(archive int64) int64 { return 2*archive + entryHold }

// Capacity is the size of the budget.
func (b *ByteBudget) Capacity() int64 { return b.total }

// DefaultImportWall and DefaultImportWallPerEntry are how long a job may run: 2 hours and 30 seconds for each entry, at most 6 hours.
// An entry is only stored here (the conversion runs later, in its own jobs), so a legitimate archive of 1000 files of 50 MiB is not cut
// off, and a job that has stalled is.
const (
	DefaultImportWall         = 2 * time.Hour
	DefaultImportWallPerEntry = 30 * time.Second
	MaxImportWall             = 6 * time.Hour
)

// SweepImports ends what an import left behind (D81): an upload that never ended (older than an hour) fails; an archive of a job that is
// over, whose delete failed, is deleted and its key cleared; an object of the import prefix that no row names is deleted. It reports how
// many things it ended or deleted. Rows come before objects (CreateImport), so an object without a row is always an orphan.
func (s *Store) SweepImports(ctx context.Context) (int, error) {
	if s.Originals == nil {
		return 0, nil
	}
	n := 0
	type item struct{ tenant, id, key string }
	var stale []item
	known := map[string]bool{}
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'importer', true)`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'failed', error = 'the upload of the archive never ended', finished_at = now(), updated_at = now()
			WHERE state = 'uploading' AND created_at < now() - interval '1 hour'`)
		if err != nil {
			return err
		}
		n += int(tag.RowsAffected())
		rows, err := tx.Query(ctx, `SELECT id::text, tenant_id::text, coalesce(zip_key, ''), state FROM knowledge_imports`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it item
			var state string
			if err := rows.Scan(&it.id, &it.tenant, &it.key, &state); err != nil {
				return err
			}
			known[it.id] = true
			if it.key != "" && (state == "done" || state == "failed") {
				stale = append(stale, it)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return n, err
	}
	for _, it := range stale {
		if err := s.Originals.Delete(ctx, it.key); err != nil {
			continue
		}
		n++
		_ = s.InTenant(ctx, it.tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE knowledge_imports SET zip_key = NULL WHERE id = $1`, it.id)
			return err
		})
	}
	// the objects, with their times when the store gives them: an object younger than an hour is not the sweeper's (it may be an upload
	// that is being made), and a row is looked for once more just before every delete, since the rows above were read before the listing
	var objs []blob.Object
	if l, ok := s.Originals.(interface {
		ListObjects(ctx context.Context, prefix string) ([]blob.Object, error)
	}); ok {
		if objs, err = l.ListObjects(ctx, importKeyPrefix); err != nil {
			return n, err
		}
	} else {
		keys, err := s.Originals.ListKeys(ctx, importKeyPrefix)
		if err != nil {
			return n, err
		}
		for _, k := range keys {
			objs = append(objs, blob.Object{Key: k}) // no time: never old enough
		}
	}
	for _, o := range objs {
		id := o.Key[strings.LastIndexByte(o.Key, '/')+1:]
		if known[id] || o.LastModified.IsZero() || time.Since(o.LastModified) < time.Hour {
			continue
		}
		if s.importRowExists(ctx, id) {
			continue
		}
		if err := s.Originals.Delete(ctx, o.Key); err == nil {
			n++
		}
	}
	return n, nil
}
func (w *ImportWorker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// Run polls until ctx ends.
func (w *ImportWorker) Run(ctx context.Context) {
	pause := w.Interval
	if pause <= 0 {
		pause = 2 * time.Second
	}
	var swept time.Time
	for {
		if time.Since(swept) > 10*time.Minute {
			swept = time.Now()
			if n, err := w.Store.SweepImports(ctx); err != nil && ctx.Err() == nil {
				w.log().Error("the import sweeper failed", "error", err)
			} else if n > 0 {
				w.log().Info("import leftovers swept", "count", n)
			}
		}
		n, err := w.Tick(ctx)
		if err != nil && ctx.Err() == nil {
			w.log().Error("the import worker failed", "error", err)
		}
		if ctx.Err() != nil {
			return
		}
		if n > 0 && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

type importJob struct {
	id, tenant, base, prefix, zipKey, requestedBy string
	defaults                                      ImportDefaults
	vis                                           importVisibility
	attempts                                      int
	createdAt                                     time.Time
	startedAt                                     *time.Time
	zipBytes                                      int64
}

// Tick works at most one job: it fails the jobs whose workers died on their last attempt, claims a queued job or one whose lease has
// lapsed - from the tenant that was served longest ago, then the oldest job - and runs it. It reports how many jobs it ran.
func (w *ImportWorker) Tick(ctx context.Context) (int, error) {
	s := w.Store
	var job *importJob
	var dead []importJob
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'importer', true)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE knowledge_imports j SET state = 'failed', error = 'the job was tried ' || j.attempts || ' times and its worker stopped each time (attempts exhausted)',
				lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now()
			WHERE state = 'running' AND lease_until < now() AND attempts >= $1 RETURNING j.id::text, j.tenant_id::text, coalesce(j.zip_key, ''), j.requested_by`, importMaxAttempts)
		if err != nil {
			return err
		}
		for rows.Next() {
			var j importJob
			if err := rows.Scan(&j.id, &j.tenant, &j.zipKey, &j.requestedBy); err != nil {
				rows.Close()
				return err
			}
			dead = append(dead, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var j importJob
		var defs, vis []byte
		err = tx.QueryRow(ctx, `WITH due AS (SELECT i.id FROM knowledge_imports i WHERE i.state = 'queued' OR (i.state = 'running' AND i.lease_until < now())
				ORDER BY (SELECT coalesce(max(x.claimed_at), 'epoch'::timestamptz) FROM knowledge_imports x WHERE x.tenant_id = i.tenant_id), i.created_at LIMIT 1 FOR UPDATE OF i SKIP LOCKED)
			UPDATE knowledge_imports i SET state = 'running', lease_owner = $1, lease_until = now() + $2::interval, attempts = i.attempts + 1, updated_at = now(),
				claimed_at = now(), started_at = coalesce(i.started_at, now())
			FROM due WHERE i.id = due.id
			RETURNING i.id::text, i.tenant_id::text, i.knowledge_base, i.path_prefix, coalesce(i.zip_key, ''), i.requested_by, i.defaults, i.visibility, i.attempts, i.created_at, i.started_at, i.zip_bytes`,
			w.Owner, w.lease().String()).Scan(&j.id, &j.tenant, &j.base, &j.prefix, &j.zipKey, &j.requestedBy, &defs, &vis, &j.attempts, &j.createdAt, &j.startedAt, &j.zipBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(defs, &j.defaults); err != nil {
			return err
		}
		if err := json.Unmarshal(vis, &j.vis); err != nil {
			return err
		}
		job = &j
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, d := range dead { // the archive of a job that is given up
		s.deleteArchiveOf(ctx, d.tenant, d.id, d.zipKey)
		_ = s.InTenant(ctx, d.tenant, func(tx pgx.Tx) error {
			return Audit(ctx, tx, d.tenant, d.requestedBy, "knowledge.import.failed", d.id, map[string]any{"error": "attempts exhausted"})
		})
	}
	if job == nil {
		return len(dead), nil
	}
	if w.Budget == nil {
		w.Budget = NewByteBudget(DefaultImportMemory)
	}
	hold := jobHold(job.zipBytes)
	if hold > w.Budget.Capacity() { // it can never fit: ended with the reason, not left to be tried again for ever
		return 1, w.fail(ctx, job, fmt.Sprintf("import memory budget too small: this archive needs %d bytes and the budget is %d (IDP_CMI_IMPORT_MEMORY_BYTES)", hold, w.Budget.Capacity()))
	}
	if !w.Budget.TryTake(hold) { // no room for it now: the job goes back as it was, with no attempt spent
		w.giveBack(ctx, job)
		return 0, nil
	}
	defer w.Budget.Give(hold)
	err = w.run(ctx, job)
	switch {
	case err == nil || errors.Is(err, errImportStopped):
		return 1, nil
	case ctx.Err() != nil: // a shutdown: the job is handed back at once, with no attempt spent, for whoever is next
		w.giveBack(ctx, job)
		return 1, nil
	}
	return 1, err
}

// giveBack puts a job this worker holds back in the queue, without spending the attempt it claimed it with.
func (w *ImportWorker) giveBack(ctx context.Context, j *importJob) {
	ctx = context.WithoutCancel(ctx)
	_ = w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'queued', attempts = greatest(attempts - 1, 0), lease_owner = NULL, lease_until = NULL, updated_at = now()
			WHERE id = $1 AND lease_owner = $2 AND state = 'running'`, j.id, w.Owner)
		return err
	})
}

var errImportStopped = errors.New("the import stopped; its lease is kept")

// archiveGone is deleteArchiveOf for a job in hand.
func (s *Store) archiveGone(ctx context.Context, j *importJob) {
	s.deleteArchiveOf(ctx, j.tenant, j.id, j.zipKey)
}

// fail ends the job as failed with the reason, audits it, and deletes its archive (the key is cleared once the object is gone).
func (w *ImportWorker) fail(ctx context.Context, j *importJob, reason string) error {
	s := w.Store
	err := s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'failed', error = $2, lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now()
			WHERE id = $1 AND state = 'running' AND lease_owner = $3`, j.id, reason, w.Owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errImportStopped
		}
		return Audit(ctx, tx, j.tenant, j.requestedBy, "knowledge.import.failed", j.id, map[string]any{"error": reason})
	})
	if err == nil {
		s.archiveGone(ctx, j)
	}
	return err
}
func importTypeLimit(media string) (int64, bool) { return OriginalLimit(media) }

// run expands the archive. It returns errImportStopped when a hook stops it or the job is no longer this worker's.
func (w *ImportWorker) run(ctx context.Context, j *importJob) error {
	s := w.Store
	data, err := s.Originals.Get(ctx, j.zipKey, ImportZipLimit)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, blob.ErrUnavailable) {
			return err // the store is not reachable now: the lease lapses and the job is taken again
		}
		return w.fail(ctx, j, "the archive is not in the store any more")
	}
	arc, err := kbzip.Open(data, w.Limits, importTypeLimit)
	if err != nil {
		return w.fail(ctx, j, importRefusal(err, w.Limits))
	}
	// the rights of the request are the rights of the job (CMI has no live roles to ask), but the base is looked at again: it may have
	// been archived, or the requester may have stopped managing it, since
	v := j.vis.view()
	var baseName, source string
	if err := s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		b, src, err := s.importBase(ctx, tx, j.tenant, v, j.base)
		if err != nil {
			return err
		}
		baseName, source = b.Name, src
		return nil
	}); err != nil {
		var se *Error
		if errors.As(err, &se) {
			return w.fail(ctx, j, "the requester may not write the knowledge base now: "+se.Message)
		}
		return err
	}
	// what is recorded already: finished entries are skipped, one that was running when the worker stopped is done again
	type recorded struct {
		state string
		doc   string
	}
	done := map[int]recorded{}
	var total int64
	finished := 0
	if err := s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT seq, state, coalesce(document_id::text, ''), bytes FROM knowledge_import_entries WHERE import_id = $1`, j.id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int
			var r recorded
			var n int64
			if err := rows.Scan(&seq, &r.state, &r.doc, &n); err != nil {
				return err
			}
			done[seq] = r
			total += n
			if r.state != "running" {
				finished++
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	wall := ImportWall(w.MaxWall, len(arc.Entries()))
	started := time.Now()
	if j.startedAt != nil {
		started = *j.startedAt
	}
	limit := w.Limits
	for seq, e := range arc.Entries() {
		if err := ctx.Err(); err != nil {
			return err
		}
		prior := done[seq]
		if prior.state != "" && prior.state != "running" {
			continue
		}
		if w.BeforeEntry != nil {
			w.BeforeEntry(j.id, seq)
		}
		if time.Since(started) > wall {
			return w.fail(ctx, j, fmt.Sprintf("the job ran over its time limit of %s", wall))
		}
		if !w.holdsLease(ctx, j) {
			return errImportStopped
		}
		// an entry that is refused is shown by the name the archive gave it (cleaned, and cut short) and has no uri
		shown, uri := displayName(e.Name), ""
		res := entryResult{}
		if e.Err != "" {
			res.err = e.Err
		} else {
			shown, uri = displayName(e.Path), w.entryURI(baseName, j.prefix, e.Path)
			if len(uri) > 2048 {
				res.err = "the uri of the entry would be longer than 2048 characters"
			} else if total >= effectiveTotal(limit) {
				res.err = fmt.Sprintf("the archive expands to more than %d bytes in total", effectiveTotal(limit))
			}
		}
		if err := w.record(ctx, j, seq, shown, uri, nil); err != nil {
			return err
		}
		if res.err == "" {
			var lost bool
			res, lost = w.importEntry(ctx, j, seq, v, baseName, source, uri, arc, e, prior.doc, prior.state == "running", effectiveTotal(limit)-total)
			if lost {
				return errImportStopped
			}
		}
		total += res.bytes
		if err := w.record(ctx, j, seq, shown, uri, &res); err != nil {
			return err
		}
		finished++
		if w.AfterEntry != nil && !w.AfterEntry(j.id, finished) {
			return errImportStopped
		}
	}
	// the job is done: the outcome is audited, and the archive goes (its key is cleared once the object is gone)
	err = s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'done', lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now()
			WHERE id = $1 AND state = 'running' AND lease_owner = $2`, j.id, w.Owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errImportStopped
		}
		var n, imported, dup, errs int
		if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE state = 'imported'), count(*) FILTER (WHERE state = 'duplicate'), count(*) FILTER (WHERE state = 'error')
			FROM knowledge_import_entries WHERE import_id = $1`, j.id).Scan(&n, &imported, &dup, &errs); err != nil {
			return err
		}
		return Audit(ctx, tx, j.tenant, j.requestedBy, "knowledge.import.done", j.id, map[string]any{"entries": n, "imported": imported, "duplicates": dup, "errors": errs})
	})
	if err != nil {
		return err
	}
	s.archiveGone(ctx, j)
	return nil
}
func effectiveTotal(l kbzip.Limits) int64 {
	if l.MaxTotal > 0 {
		return l.MaxTotal
	}
	return kbzip.DefaultMaxTotal
}

func importRefusal(err error, l kbzip.Limits) string {
	switch {
	case errors.Is(err, kbzip.ErrNotZip):
		return "the body is not a zip archive"
	case errors.Is(err, kbzip.ErrTooManyEntries):
		n := l.MaxEntries
		if n <= 0 {
			n = kbzip.DefaultMaxEntries
		}
		return fmt.Sprintf("the archive has more than %d entries", n)
	case errors.Is(err, kbzip.ErrTooLarge):
		return fmt.Sprintf("the archive expands to more than %d bytes in total", effectiveTotal(l))
	case errors.Is(err, kbzip.ErrOverlap):
		return "the entries of the archive overlap, or lie outside its data"
	case errors.Is(err, kbzip.ErrDirectory):
		return "the central directory of the archive is not acceptable"
	}
	return "the archive could not be read"
}

// holdsLease renews the lease and says whether the job is still this worker's: erasing the requester ends it, another worker may have it.
func (w *ImportWorker) holdsLease(ctx context.Context, j *importJob) bool {
	held := false
	_ = w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET lease_until = now() + $3::interval, updated_at = now() WHERE id = $1 AND state = 'running' AND lease_owner = $2`, j.id, w.Owner, w.lease().String())
		held = err == nil && tag.RowsAffected() == 1
		return err
	})
	return held
}

// entryURI is kb://<base>/<prefix>/<path>, every segment percent-encoded (a uri is visible ASCII).
func (w *ImportWorker) entryURI(base, prefix, path string) string {
	segs := []string{}
	if prefix != "" {
		segs = append(segs, strings.Split(prefix, "/")...)
	}
	if path != "" {
		segs = append(segs, strings.Split(path, "/")...)
	}
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return cmi.KnowledgeURIPrefix(base) + strings.Join(segs, "/")
}

type entryResult struct {
	doc, dupID, dupURI, err string
	bytes                   int64
}

// record writes the entry: as running (res nil) before it is worked, and with its outcome after. Both are written only while the job is
// still this worker's - the lease is checked in the same statement - and a worker that lost it gets errImportStopped and writes nothing.
func (w *ImportWorker) record(ctx context.Context, j *importJob, seq int, path, uri string, res *entryResult) error {
	return w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		var n int64
		if res == nil {
			tag, err := tx.Exec(ctx, `INSERT INTO knowledge_import_entries (import_id, tenant_id, seq, path, uri) SELECT i.id, i.tenant_id, $2, $3, $4 FROM knowledge_imports i
				WHERE i.id = $1 AND i.state = 'running' AND i.lease_owner = $5
				ON CONFLICT (import_id, seq) DO UPDATE SET updated_at = now()`, j.id, seq, path, uri, w.Owner)
			if err != nil {
				return err
			}
			n = tag.RowsAffected()
		} else {
			state := "imported"
			switch {
			case res.err != "":
				state = "error"
			case res.dupID != "":
				state = "duplicate"
			}
			tag, err := tx.Exec(ctx, `UPDATE knowledge_import_entries e SET state = $3, document_id = coalesce(nullif($4, '')::uuid, e.document_id), duplicate_of_id = nullif($5, '')::uuid, duplicate_of_uri = $6, error = $7, bytes = $8, updated_at = now()
				WHERE e.import_id = $1 AND e.seq = $2 AND EXISTS (SELECT 1 FROM knowledge_imports i WHERE i.id = $1 AND i.state = 'running' AND i.lease_owner = $9)`,
				j.id, seq, state, res.doc, res.dupID, res.dupURI, res.err, res.bytes, w.Owner)
			if err != nil {
				return err
			}
			n = tag.RowsAffected()
		}
		if n == 0 {
			return errImportStopped
		}
		return nil
	})
}

// setEntryDocument remembers the document an entry created, before its original is stored, so that a restart finds it. It is written only
// while the job is still this worker's (the lease is checked in the same statement); false says it is not.
func (w *ImportWorker) setEntryDocument(ctx context.Context, j *importJob, seq int, doc string) bool {
	held := false
	_ = w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_import_entries e SET document_id = $3::uuid WHERE e.import_id = $1 AND e.seq = $2
			AND EXISTS (SELECT 1 FROM knowledge_imports i WHERE i.id = $1 AND i.state = 'running' AND i.lease_owner = $4)`, j.id, seq, doc, w.Owner)
		held = err == nil && tag.RowsAffected() == 1
		return err
	})
	return held
}

// importEntry takes one file through the upload path. It never returns an error: what went wrong is the entry's error. lost says the
// job stopped being this worker's meanwhile: nothing more is done for it.
func (w *ImportWorker) importEntry(ctx context.Context, j *importJob, seq int, v Visibility, baseName, source, uri string, arc *kbzip.Archive, e kbzip.Entry, priorDoc string, resumed bool, roomLeft int64) (res entryResult, lost bool) {
	s := w.Store
	limit, _ := OriginalLimit(e.Media)
	data, emitted, err := arc.ReadN(e, min(limit, max(roomLeft, 0)+1))
	res.bytes = emitted // every byte the reader produced counts against the total, a refused entry's too
	if err != nil {
		switch {
		case errors.Is(err, kbzip.ErrRatio):
			res.err = fmt.Sprintf("the compression ratio is above %d", kbzip.MaxRatio)
		case errors.Is(err, kbzip.ErrTooLarge):
			if roomLeft < limit {
				res.err = "the archive expands to more than its limit in total"
			} else {
				res.err = fmt.Sprintf("the file is larger than the limit of its type (%d bytes)", limit)
			}
		default:
			res.err = "the entry is corrupt"
		}
		return res, false
	}
	if len(data) == 0 {
		res.err = "the file is empty"
		return res, false
	}
	title := strings.TrimSuffix(pathBase(e.Path), pathExt(e.Path))
	if strings.TrimSpace(title) == "" {
		title = pathBase(e.Path)
	}
	if len(title) > 500 {
		title = strings.ToValidUTF8(title[:500], "")
	}
	// the metadata is the request's, whatever the archive holds: the PDP decided on it (the review of KB5)
	in := cmi.Document{Source: source, URI: uri, Title: title, KnowledgeBase: baseName, Sensitivity: j.defaults.Sensitivity, DocType: j.defaults.DocType,
		ValidFrom: j.defaults.ValidFrom, ReviewDue: j.defaults.ReviewDue, Owner: j.defaults.Owner, Entities: j.defaults.Entities}
	text := ""
	if kbzip.IsText(e.Media) {
		if !utf8.Valid(data) {
			res.err = "the text file is not valid UTF-8"
			return res, false
		}
		if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
			res.err = "an archive inside the archive is not accepted"
			return res, false
		}
		text = string(data)
	} else {
		in.AwaitsOriginal = true // the version waits for the text of the original that is stored next
		text = "Waiting for the text of " + title
	}
	docID := priorDoc
	if docID == "" && resumed {
		docID = w.findOrphan(ctx, j, uri)
	}
	created := false // this attempt made the version: only then is it this attempt's to withdraw
	if docID != "" { // a restart: what the first attempt made is carried on, not made twice
		if r, ok := w.outcomeOf(ctx, j, docID); ok {
			r.bytes = res.bytes
			return r, false
		}
	} else {
		if w.BeforeCreate != nil {
			w.BeforeCreate(j.id, seq)
		}
		fence := &LeaseFence{JobID: j.id, Owner: w.Owner, Seq: seq}
		// a text file is its own text: the version waits, text and all, for its original; fenced by the job's lease as the writes are
		doc, err := s.CreateMemberDocumentFenced(ctx, j.tenant, in, text, v, kbzip.IsText(e.Media), fence)
		if errors.Is(err, ErrLeaseLost) {
			return res, true
		}
		if err != nil {
			res.err = entryError(err)
			return res, false
		}
		docID, created = doc.ID, true
		if !w.setEntryDocument(ctx, j, seq, docID) {
			return res, true
		}
	}
	res.doc = docID // an entry that fails from here keeps its version's id: erasing the document covers its path
	if !w.holdsLease(ctx, j) {
		return res, true
	}
	if w.BeforePut != nil {
		w.BeforePut(j.id, seq)
	}
	fence := &LeaseFence{JobID: j.id, Owner: w.Owner, Seq: seq}
	out, err := s.PutOriginalFenced(ctx, j.tenant, docID, v, e.Media, &BytesBody{B: data}, fence)
	if errors.Is(err, ErrLeaseLost) {
		return res, true
	}
	if err != nil {
		res.err = entryError(err)
		if created { // no half-made document is left behind: a version this attempt made is withdrawn; one it found is not its to withdraw
			if _, rerr := s.RevokeMemberDocumentFenced(context.WithoutCancel(ctx), j.tenant, docID, "import entry failed", v, fence); errors.Is(rerr, ErrLeaseLost) {
				return res, true // the job is another worker's now: what it made is its to settle
			} else if rerr != nil && s.Log != nil {
				s.Log.Error("a version of a failed import entry could not be withdrawn", "document", docID, "error", rerr)
			}
		}
		return res, false
	}
	if out.Duplicate != nil {
		res.dupID, res.dupURI = out.Duplicate.DocumentID, out.Duplicate.URI
	}
	return res, false
}

// displayName is a name the database can hold and a person can be shown: invalid UTF-8, control characters, format and bidi characters
// become one replacement character each, and it is cut to 1 KiB.
func displayName(name string) string {
	name = strings.ToValidUTF8(name, "\uFFFD")
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return '\uFFFD'
		}
		return r
	}, name)
	if len(name) > 1024 {
		name = strings.ToValidUTF8(name[:1024], "")
	}
	return name
}
func pathBase(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func pathExt(p string) string {
	b := pathBase(p)
	if i := strings.LastIndexByte(b, '.'); i > 0 {
		return b[i:]
	}
	return ""
}

func entryError(err error) string {
	var se *Error
	if errors.As(err, &se) {
		return strings.ToLower(se.Code) + ": " + se.Message
	}
	return "internal error"
}

// findOrphan finds the version a stopped attempt made for this uri and did not give an original to.
func (w *ImportWorker) findOrphan(ctx context.Context, j *importJob, uri string) string {
	var id string
	_ = w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT d.id::text FROM knowledge_documents d JOIN knowledge_bases kb ON kb.id = d.knowledge_base_id
			WHERE kb.name = $1 AND d.uri = $2 AND d.created_by = $3 AND d.created_at >= $4 AND d.original_key IS NULL AND d.erasure_id IS NULL AND d.status IN ('pending', 'active')
			ORDER BY d.version DESC LIMIT 1`, cmi.BaseOfURI(uri), uri, j.requestedBy, j.createdAt).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	})
	return id
}

// outcomeOf says what became of a document an earlier attempt already finished: a duplicate (and of what), a version with its original
// stored. ok is false when the document still lacks its original (it is carried on).
func (w *ImportWorker) outcomeOf(ctx context.Context, j *importJob, docID string) (r entryResult, ok bool) {
	_ = w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		var status string
		var held bool
		if err := tx.QueryRow(ctx, `SELECT status, original_key IS NOT NULL FROM knowledge_documents WHERE id = $1`, docID).Scan(&status, &held); err != nil {
			return nil
		}
		switch {
		case status == "duplicate":
			var id, uri string
			if err := tx.QueryRow(ctx, `SELECT a.document_id::text, c.uri FROM knowledge_aliases a JOIN knowledge_documents c ON c.id = a.document_id WHERE a.duplicate_document_id = $1`, docID).Scan(&id, &uri); err == nil {
				r, ok = entryResult{doc: docID, dupID: id, dupURI: uri}, true
			}
		case held:
			r, ok = entryResult{doc: docID}, true
		}
		return nil
	})
	return r, ok
}

// importRowExists says whether a job row has this id, in any tenant.
func (s *Store) importRowExists(ctx context.Context, id string) bool {
	if !IsUUID(id) {
		return false
	}
	var n int
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'importer', true)`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_imports WHERE id = $1`, id).Scan(&n)
	})
	return err != nil || n > 0 // when in doubt the archive stays
}

// ---- erasure ---------------------------------------------------------------------------------------------------------------

// anonymizeImportsOf ends the jobs of a subject that are still open and clears what names them or their files, keeping the archive
// keys until deleteImportRecords has removed the objects (the content domain of a subject erasure). The entries go with the job.
func anonymizeImportsOf(ctx context.Context, tx pgx.Tx, subject string) (int, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge_import_entries WHERE import_id IN (SELECT id FROM knowledge_imports WHERE requested_by = $1)`, subject); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET requested_by = $2, visibility = '{}', defaults = '{}', path_prefix = '', knowledge_base = '', error = '',
			state = CASE WHEN state IN ('uploading', 'queued', 'running') THEN 'failed' ELSE state END, lease_owner = NULL, lease_until = NULL, updated_at = now()
		WHERE requested_by = $1`, subject, Erased)
	return int(tag.RowsAffected()), err
}

// deleteImportRecords deletes the archives of the erased importers' jobs from the store and then the job rows (the originals domain).
func (s *Store) deleteImportRecords(ctx context.Context, tenant string) (int, error) {
	var keys []string
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT zip_key FROM knowledge_imports WHERE requested_by = $1 AND zip_key IS NOT NULL`, Erased)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			keys = append(keys, k)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	if s.Originals == nil && len(keys) > 0 {
		return 0, fail("NOT_CONFIGURED", "import archives are kept but no original store is configured")
	}
	for _, k := range keys {
		if err := s.Originals.Delete(ctx, k); err != nil {
			return 0, err
		}
	}
	n := 0
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM knowledge_imports WHERE requested_by = $1`, Erased)
		n = int(tag.RowsAffected())
		return err
	})
	return n, err
}

func (w *ImportWorker) lease() time.Duration {
	if w.Lease <= 0 {
		return 5 * time.Minute
	}
	return w.Lease
}

// ImportWall is how long a job may run: what the worker was given, or 2 hours and 30 seconds for each entry, at most 6 hours.
func ImportWall(set time.Duration, entries int) time.Duration {
	if set > 0 {
		return set
	}
	return min(DefaultImportWall+time.Duration(entries)*DefaultImportWallPerEntry, MaxImportWall)
}
