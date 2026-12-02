package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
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

// ImportZipLimit is the largest archive that is accepted: it has to be kept in the object store and read into memory to be expanded.
const ImportZipLimit = 256 << 20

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
// another member's personal base is not found, for everyone. It returns the base's name and its source's.
func (s *Store) importBase(ctx context.Context, tx pgx.Tx, tenant string, v Visibility, name string) (baseName, source string, err error) {
	var b *baseRow
	if name == cmi.PersonalAlias {
		b, err = loadPersonalBase(ctx, tx, v.Subject, false)
		if errors.Is(err, pgx.ErrNoRows) {
			var src *cmi.Source
			row := tx.QueryRow(ctx, `SELECT `+sourceCols+` FROM sources WHERE kind = 'user' ORDER BY name LIMIT 1`)
			if src, err = scanSource(row); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "", "", fail("INVALID", "no user source is registered: a personal knowledge base needs one")
				}
				return "", "", err
			}
			b, err = ensurePersonalBase(ctx, tx, tenant, src, v.Subject)
		}
		if err != nil {
			return "", "", err
		}
	} else {
		if b, err = loadBase(ctx, tx, name, false); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", "", fail("NOT_FOUND", "knowledge base %s is not registered", name)
			}
			return "", "", err
		}
		if b.ScopeKind == cmi.ScopeTenant && !isAdmin(v.Roles) {
			// a base that every member of the tenant may read is not "not found" to them: they may not import into it
			return "", "", fail("FORBIDDEN", "only an administrator imports an archive into an enterprise knowledge base")
		}
	}
	if err := b.canWrite(ctx, tx, v, true); err != nil {
		return "", "", err
	}
	if err := tx.QueryRow(ctx, `SELECT name FROM sources WHERE id = $1`, b.SourceID).Scan(&source); err != nil {
		return "", "", err
	}
	return b.Name, source, nil
}

// CheckImport is the permission check of an import request, run before the body is read.
func (s *Store) CheckImport(ctx context.Context, tenant string, v Visibility, base string) error {
	if s.Originals == nil {
		return fail("NOT_CONFIGURED", "no original store is configured")
	}
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		_, _, err := s.importBase(ctx, tx, tenant, v, base)
		return err
	})
}

// CreateImport keeps the archive in the object store and queues the job. The permission is decided again here, with the base found.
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
	var dbTenant, baseName string
	if err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		var err error
		if baseName, _, err = s.importBase(ctx, tx, tenant, v, base); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT current_tenant()::text`).Scan(&dbTenant)
	}); err != nil {
		return "", err
	}
	key := importKeyPrefix + dbTenant + "/" + id
	if err := s.Originals.Put(ctx, key, archive); err != nil {
		return "", unavailable(err)
	}
	vis, _ := json.Marshal(importVisibility{Subject: v.Subject, Roles: rolesOrEmpty(v.Roles), Ceiling: v.Ceiling, ExcludeSources: v.ExcludeSources, Client: v.Client, Actor: v.Actor, MayNameMembers: v.MayNameMembers})
	defs, _ := json.Marshal(def)
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		// the base is looked at again under the same transaction as the row: it may have been archived since
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		if _, _, err := s.importBase(ctx, tx, tenant, v, base); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_imports (id, tenant_id, knowledge_base, path_prefix, defaults, visibility, requested_by, zip_key, zip_bytes)
			VALUES ($1, current_tenant(), $2, $3, $4, $5, $6, $7, $8)`, id, baseName, prefix, defs, vis, v.Subject, key, len(archive)); err != nil {
			return err
		}
		return Audit(ctx, tx, tenant, v.Subject, "knowledge.import.create", id, map[string]any{"base": baseName, "bytes": len(archive)})
	})
	if err != nil {
		if derr := s.Originals.Delete(context.WithoutCancel(ctx), key); derr != nil && s.Log != nil {
			s.Log.Error("the archive of an import that was not queued could not be deleted", "key", key, "error", derr)
		}
		return "", err
	}
	return id, nil
}

// GetImport returns an import with the entries finished so far. Only the one who asked for it and an administrator see it; for anyone
// else it is not there.
func (s *Store) GetImport(ctx context.Context, tenant, id string, v Visibility) (*cmi.Import, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "import not found")
	}
	var out *cmi.Import
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var state, errText string
		err := tx.QueryRow(ctx, `SELECT state, error FROM knowledge_imports WHERE id = $1 AND (requested_by = $2 OR $3)`, id, v.Subject, isAdmin(v.Roles)).Scan(&state, &errText)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail("NOT_FOUND", "import not found")
		}
		if err != nil {
			return err
		}
		out = &cmi.Import{ID: id, Status: cmi.ImportRunning, Entries: []cmi.ImportEntry{}, Error: errText}
		if state == "done" || state == "failed" {
			out.Status = state
		}
		rows, err := tx.Query(ctx, `SELECT path, uri, state, coalesce(document_id::text, ''), coalesce(duplicate_of_id::text, ''), duplicate_of_uri, error
			FROM knowledge_import_entries WHERE import_id = $1 AND state <> 'running' ORDER BY seq`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e cmi.ImportEntry
			var st, docID, dupID, dupURI string
			if err := rows.Scan(&e.Path, &e.URI, &st, &docID, &dupID, &dupURI, &e.Error); err != nil {
				return err
			}
			e.DocumentID = docID
			if dupID != "" {
				e.DuplicateOf = &cmi.DuplicateOf{DocumentID: dupID, URI: dupURI}
			}
			switch st {
			case "imported":
				out.Counts.Imported++
			case "duplicate":
				out.Counts.Duplicates++
			case "error":
				out.Counts.Errors++
			}
			out.Counts.Total++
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
}

func (w *ImportWorker) lease() time.Duration {
	if w.Lease <= 0 {
		return 5 * time.Minute
	}
	return w.Lease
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
	for {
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
}

// Tick works at most one job: it fails the jobs whose workers died on their last attempt, claims a queued job or one whose lease has
// lapsed, and runs it. It reports how many jobs it ran.
func (w *ImportWorker) Tick(ctx context.Context) (int, error) {
	s := w.Store
	var job *importJob
	var dead []importJob
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'importer', true)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH old AS (SELECT id, coalesce(zip_key, '') AS zip_key FROM knowledge_imports WHERE state = 'running' AND lease_until < now() AND attempts >= $1 FOR UPDATE)
			UPDATE knowledge_imports j SET state = 'failed', error = 'the job was tried ' || j.attempts || ' times and its worker stopped each time (attempts exhausted)',
				zip_key = NULL, lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now()
			FROM old WHERE j.id = old.id RETURNING j.id::text, j.tenant_id::text, old.zip_key, j.requested_by`, importMaxAttempts)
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
		err = tx.QueryRow(ctx, `WITH due AS (SELECT id FROM knowledge_imports WHERE state = 'queued' OR (state = 'running' AND lease_until < now()) ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
			UPDATE knowledge_imports i SET state = 'running', lease_owner = $1, lease_until = now() + $2::interval, attempts = i.attempts + 1, updated_at = now()
			FROM due WHERE i.id = due.id
			RETURNING i.id::text, i.tenant_id::text, i.knowledge_base, i.path_prefix, coalesce(i.zip_key, ''), i.requested_by, i.defaults, i.visibility, i.attempts, i.created_at`,
			w.Owner, w.lease().String()).Scan(&j.id, &j.tenant, &j.base, &j.prefix, &j.zipKey, &j.requestedBy, &defs, &vis, &j.attempts, &j.createdAt)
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
		s.deleteImportArchive(ctx, d.zipKey)
		_ = s.InTenant(ctx, d.tenant, func(tx pgx.Tx) error {
			return Audit(ctx, tx, d.tenant, d.requestedBy, "knowledge.import.failed", d.id, map[string]any{"error": "attempts exhausted"})
		})
	}
	if job == nil {
		return len(dead), nil
	}
	if err := w.run(ctx, job); err != nil && !errors.Is(err, errImportStopped) {
		return 1, err
	}
	return 1, nil
}

var errImportStopped = errors.New("the import stopped; its lease is kept")

func (s *Store) deleteImportArchive(ctx context.Context, key string) {
	if key == "" || s.Originals == nil {
		return
	}
	if err := s.Originals.Delete(context.WithoutCancel(ctx), key); err != nil && s.Log != nil {
		s.Log.Error("the archive of an import could not be deleted", "key", key, "error", err)
	}
}

// fail ends the job as failed with the reason, deletes its archive and audits it.
func (w *ImportWorker) fail(ctx context.Context, j *importJob, reason string) error {
	s := w.Store
	err := s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'failed', error = $2, zip_key = NULL, lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now()
			WHERE id = $1 AND state = 'running'`, j.id, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		return Audit(ctx, tx, j.tenant, j.requestedBy, "knowledge.import.failed", j.id, map[string]any{"error": reason})
	})
	s.deleteImportArchive(ctx, j.zipKey)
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
	v := j.vis.view()
	var baseName, source string
	if err := s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		var err error
		baseName, source, err = s.importBase(ctx, tx, j.tenant, v, j.base)
		return err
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
	limit := w.Limits
	for seq, e := range arc.Entries() {
		if err := ctx.Err(); err != nil {
			return err
		}
		prior := done[seq]
		if prior.state != "" && prior.state != "running" {
			continue
		}
		if !w.holdsLease(ctx, j) {
			return errImportStopped
		}
		// an entry that is refused is shown by the name the archive gave it (as far as the database can hold it) and has no uri
		shown, uri := displayName(e.Name), ""
		res := entryResult{}
		if e.Err != "" {
			res.err = e.Err
		} else {
			shown, uri = e.Path, w.entryURI(baseName, j.prefix, e.Path)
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
			res = w.importEntry(ctx, j, seq, v, baseName, source, uri, arc, e, prior.doc, prior.state == "running", effectiveTotal(limit)-total)
			total += res.bytes
		}
		if err := w.record(ctx, j, seq, shown, uri, &res); err != nil {
			return err
		}
		finished++
		if w.AfterEntry != nil && !w.AfterEntry(j.id, finished) {
			return errImportStopped
		}
	}
	// the job is done: the archive goes, the outcome is audited
	err = s.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET state = 'done', zip_key = NULL, lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now()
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
	s.deleteImportArchive(ctx, j.zipKey)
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

// record writes the entry: as running (res nil) before it is worked, and with its outcome after.
func (w *ImportWorker) record(ctx context.Context, j *importJob, seq int, path, uri string, res *entryResult) error {
	return w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		if res == nil {
			_, err := tx.Exec(ctx, `INSERT INTO knowledge_import_entries (import_id, tenant_id, seq, path, uri) SELECT $1, i.tenant_id, $2, $3, $4 FROM knowledge_imports i WHERE i.id = $1
				ON CONFLICT (import_id, seq) DO UPDATE SET updated_at = now()`, j.id, seq, path, uri)
			return err
		}
		state := "imported"
		switch {
		case res.err != "":
			state = "error"
		case res.dupID != "":
			state = "duplicate"
		}
		_, err := tx.Exec(ctx, `UPDATE knowledge_import_entries SET state = $3, document_id = nullif($4, '')::uuid, duplicate_of_id = nullif($5, '')::uuid, duplicate_of_uri = $6, error = $7, bytes = $8, updated_at = now()
			WHERE import_id = $1 AND seq = $2`, j.id, seq, state, res.doc, res.dupID, res.dupURI, res.err, res.bytes)
		return err
	})
}

// setEntryDocument remembers the document an entry created, before its original is stored, so that a restart finds it.
func (w *ImportWorker) setEntryDocument(ctx context.Context, j *importJob, seq int, doc string) {
	_ = w.Store.InTenant(ctx, j.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_import_entries SET document_id = $3::uuid WHERE import_id = $1 AND seq = $2`, j.id, seq, doc)
		return err
	})
}

// importEntry takes one file through the upload path. It never returns an error: what went wrong is the entry's error.
func (w *ImportWorker) importEntry(ctx context.Context, j *importJob, seq int, v Visibility, baseName, source, uri string, arc *kbzip.Archive, e kbzip.Entry, priorDoc string, resumed bool, roomLeft int64) (res entryResult) {
	s := w.Store
	limit, _ := OriginalLimit(e.Media)
	data, err := arc.Read(e, min(limit, max(roomLeft, 0)+1))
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
		return res
	}
	res.bytes = int64(len(data))
	if len(data) == 0 {
		res.err = "the file is empty"
		return res
	}
	title := strings.TrimSuffix(pathBase(e.Path), pathExt(e.Path))
	if strings.TrimSpace(title) == "" {
		title = pathBase(e.Path)
	}
	if len(title) > 500 {
		title = strings.ToValidUTF8(title[:500], "")
	}
	in := cmi.Document{Source: source, URI: uri, Title: title, KnowledgeBase: baseName, Sensitivity: j.defaults.Sensitivity, DocType: j.defaults.DocType,
		ValidFrom: j.defaults.ValidFrom, ReviewDue: j.defaults.ReviewDue, Owner: j.defaults.Owner, Entities: j.defaults.Entities}
	text := ""
	if kbzip.IsText(e.Media) {
		if !utf8.Valid(data) {
			res.err = "the text file is not valid UTF-8"
			return res
		}
		if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
			res.err = "an archive inside the archive is not accepted"
			return res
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
	if docID != "" { // a restart: what the first attempt made is carried on, not made twice
		if r, ok := w.outcomeOf(ctx, j, docID); ok {
			r.bytes = res.bytes
			return r
		}
	} else {
		doc, err := s.CreateMemberDocument(ctx, j.tenant, in, text, v)
		if err != nil {
			res.err = entryError(err)
			return res
		}
		docID = doc.ID
		w.setEntryDocument(ctx, j, seq, docID)
	}
	out, err := s.PutOriginalOrDuplicate(ctx, j.tenant, docID, v, e.Media, bytes.NewReader(data))
	if err != nil {
		res.err = entryError(err)
		// no half-made document is left behind: the version is withdrawn
		if _, rerr := s.RevokeMemberDocument(context.WithoutCancel(ctx), j.tenant, docID, "import entry failed", v, 0); rerr != nil && s.Log != nil {
			s.Log.Error("a version of a failed import entry could not be withdrawn", "document", docID, "error", rerr)
		}
		return res
	}
	res.doc = docID
	if out.Duplicate != nil {
		res.dupID, res.dupURI = out.Duplicate.DocumentID, out.Duplicate.URI
	}
	return res
}

// displayName is a name the database can hold: invalid UTF-8 becomes one replacement character per run, and NUL goes.
func displayName(name string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(name, "\uFFFD"), "\x00", "")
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

// ---- erasure ---------------------------------------------------------------------------------------------------------------

// anonymizeImportsOf ends the jobs of a subject that are still open and clears what names them or their files, keeping the archive
// keys until deleteImportRecords has removed the objects (the content domain of a subject erasure). The entries go with the job.
func anonymizeImportsOf(ctx context.Context, tx pgx.Tx, subject string) (int, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge_import_entries WHERE import_id IN (SELECT id FROM knowledge_imports WHERE requested_by = $1)`, subject); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE knowledge_imports SET requested_by = $2, visibility = '{}', defaults = '{}', path_prefix = '', knowledge_base = '', error = '',
			state = CASE WHEN state IN ('queued', 'running') THEN 'failed' ELSE state END, lease_owner = NULL, lease_until = NULL, updated_at = now()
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
