package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/blob"
	"idp-cmi/internal/cmi"
)

// OriginalStore keeps the bytes of a document's original. The database holds only the key and the digest.
type OriginalStore interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string, max int64) ([]byte, error)
	Delete(ctx context.Context, key string) error
	// ListKeys lists every key under prefix: the erasure sweeps the whole prefix of a document, so an object whose delete
	// once failed, or whose upload was never recorded, does not outlive the document (D54).
	ListKeys(ctx context.Context, prefix string) ([]string, error)
}

// originalOpener is the optional streaming read of a store (the S3 client has it).
type originalOpener interface {
	Open(ctx context.Context, key string, max int64) (io.ReadCloser, error)
}

// documentPrefix is where every object of a document is: kb/<tenant>/<document id>/.
func documentPrefix(tenant, docID string) string { return fmt.Sprintf("kb/%s/%s/", tenant, docID) }

// OriginalType is an accepted media type of an original, the size it may have and the extension a download is named with.
type OriginalType struct {
	Max int64
	Ext string
}

// originalTypes is the upload allow-list (plan section 2.2): scans, decks and PDF may be 50 MiB, the other
// allowed types 25 MiB. The stored media type is checked against it again on download (D54).
var originalTypes = map[string]OriginalType{
	"application/pdf": {50 << 20, "pdf"},
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": {50 << 20, "pptx"},
	"image/png":  {50 << 20, "png"},
	"image/jpeg": {50 << 20, "jpg"},
	"image/tiff": {50 << 20, "tiff"},
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": {25 << 20, "docx"},
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":       {25 << 20, "xlsx"},
	"text/plain":    {25 << 20, "txt"},
	"text/markdown": {25 << 20, "md"},
	"text/html":     {25 << 20, "html"},
}

// LargestOriginal is the largest size any accepted original type may have.
func LargestOriginal() int64 {
	var m int64
	for _, t := range originalTypes {
		m = max(m, t.Max)
	}
	return m
}

// OriginalLimit is the largest accepted original for a media type.
func OriginalLimit(media string) (int64, bool) {
	t, ok := originalTypes[media]
	return t.Max, ok
}

// OriginalFile is a stored original as a download.
type OriginalFile struct {
	Body      io.ReadCloser // verified against the recorded digest; an unlinked temporary file
	Size      int64
	MediaType string // from the allow-list; application/octet-stream when the stored one no longer is
	Name      string // a safe file name: original-<first eight of the document id>.<extension>
}

// originalObjectKey is the key of one upload: kb/<tenant>/<document id>/<version>/<upload id>. The id is the
// database's canonical spelling, the upload id is new for every upload (D54).
func originalObjectKey(tenant, docID string, version int, upload string) string {
	return fmt.Sprintf("kb/%s/%s/%d/%s", tenant, docID, version, upload)
}

func setOriginal(d *cmi.Document, media string, size int64, sum string) {
	if sum == "" {
		return
	}
	d.Original = &cmi.Original{MediaType: media, ByteSize: size, SHA256: sum}
}

// originalTarget is what a permission check finds before an original is read or written.
type originalTarget struct {
	tenant   string // the database's spelling of the tenant id (the token may spell it in upper case)
	id       string // the database's spelling
	version  int
	base     string
	key      string // the object the row points to now ("" for none)
	sum      string
	size     int64
	media    string
	baseName string
}

// findForOriginal finds the document the caller may read (D53, D7, D23) and, when write, may attach an original to. It
// runs before any body is read. A document the caller cannot read, or whose base the caller may not write, is not found.
func findForOriginal(ctx context.Context, tx pgx.Tx, tenant string, v Visibility, id string, write bool) (*originalTarget, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "document not found")
	}
	var t originalTarget
	err := tx.QueryRow(ctx, `SELECT current_tenant()::text, d.id::text, d.version, kb.name, coalesce(d.original_key, ''), coalesce(d.original_sha256, ''), coalesce(d.original_byte_size, 0), coalesce(d.original_media_type, '')
		FROM knowledge_documents d JOIN sources s ON s.id = d.source_id JOIN knowledge_bases kb ON kb.id = d.knowledge_base_id, LATERAL (SELECT d.status, d.valid_until, d.sensitivity, d.acl_subjects, d.acl_roles) x
		WHERE d.id = $5`+memberDocSQL(v, !write), v.Subject, rolesOrEmpty(v.Roles), rank(v.Ceiling), excluded(v), id).
		Scan(&t.tenant, &t.id, &t.version, &t.baseName, &t.key, &t.sum, &t.size, &t.media)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail("NOT_FOUND", "document not found")
	}
	if err != nil {
		return nil, err
	}
	if write {
		b, err := loadBase(ctx, tx, t.baseName, false)
		if err != nil {
			return nil, err
		}
		if err := b.canWrite(ctx, tx, v, true); err != nil {
			if se, ok := err.(*Error); ok && (se.Code == "FORBIDDEN" || se.Code == "NOT_FOUND") {
				return nil, fail("NOT_FOUND", "document not found")
			}
			return nil, err
		}
	} else if err := auditPersonalRead(ctx, tx, tenant, v, t.baseName, t.id, "original"); err != nil {
		return nil, err
	}
	return &t, nil
}

// unavailable maps the object store's "not reachable yet" to 503.
func unavailable(err error) error {
	if errors.Is(err, blob.ErrUnavailable) {
		return fail("NOT_CONFIGURED", "the original store is not reachable")
	}
	return err
}

// CheckOriginalWrite is the permission check of a PUT of an original, run before the body is read: the store is
// there, the media type is allowed, and the caller may attach an original to the document.
func (s *Store) CheckOriginalWrite(ctx context.Context, tenant, id string, v Visibility, media string) error {
	if s.Originals == nil {
		return fail("NOT_CONFIGURED", "no original store is configured")
	}
	if _, ok := originalTypes[media]; !ok {
		return fail("INVALID", "media type %s is not accepted", media)
	}
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		_, err := findForOriginal(ctx, tx, tenant, v, id, true)
		return err
	})
}

// BytesBody is a body that is bytes the caller holds already (the import worker's entry): PutOriginalOrDuplicate hashes and stores them
// without making a second copy.
type BytesBody struct{ B []byte }

// Read makes it an io.Reader, for the callers that do not know better.
func (b *BytesBody) Read(p []byte) (int, error) {
	if len(b.B) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.B)
	b.B = b.B[n:]
	return n, nil
}

// isTextMedia says the media type is a text file whose bytes are its own text.
func isTextMedia(media string) bool { return media == "text/markdown" || media == "text/plain" }

// OriginalResult is what storing an original came to: the version with its original recorded, or - when another document of the
// base already holds the same bytes (D81) - the document that holds them.
type OriginalResult struct {
	Document  *cmi.Document
	Duplicate *cmi.DuplicateOf
}

// PutOriginal is PutOriginalOrDuplicate for a caller that wants the document: a version that turned out to be a duplicate is
// returned as it is now (status duplicate, no original).
func (s *Store) PutOriginal(ctx context.Context, tenant, id string, v Visibility, media string, body io.Reader) (*cmi.Document, error) {
	r, err := s.PutOriginalOrDuplicate(ctx, tenant, id, v, media, body)
	if err != nil {
		return nil, err
	}
	return r.Document, nil
}

// PutOriginalOrDuplicate stores the file for one document version and records its digest (D54). The permission is checked
// first; the body is then read once, hashed while it is read, and refused above the limit of its type. Every
// upload has its own object key; the row is updated only if it still points to the object this upload started
// from and the document is not erased; the object it replaced is deleted after the commit. A failure leaves the
// previous original in place.
func (s *Store) PutOriginalOrDuplicate(ctx context.Context, tenant, id string, v Visibility, media string, body io.Reader) (*OriginalResult, error) {
	return s.putOriginal(ctx, tenant, id, v, media, body, nil)
}

// LeaseFence ties a write to the lease of an import job and to the entry it is for: the write is made only while the job is still the
// worker's and the entry is still waiting for its outcome, decided in the same transaction as the write.
type LeaseFence struct {
	JobID, Owner string
	Seq          int
}

// ErrLeaseLost is returned by a write that was fenced and found the job no longer the worker's.
var ErrLeaseLost = errors.New("the import job is no longer this worker's")

// holds says whether the job is still the fence's owner's and its entry has no outcome yet. The rows are locked until the transaction ends.
func (f *LeaseFence) holds(ctx context.Context, tx pgx.Tx) error {
	if f == nil {
		return nil
	}
	var ok bool
	err := tx.QueryRow(ctx, `SELECT i.state = 'running' AND i.lease_owner = $2 AND i.lease_until > now() AND coalesce(e.state, 'running') = 'running'
		FROM knowledge_imports i LEFT JOIN knowledge_import_entries e ON e.import_id = i.id AND e.seq = $3 WHERE i.id = $1 FOR SHARE OF i`, f.JobID, f.Owner, f.Seq).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !ok) {
		return ErrLeaseLost
	}
	return err
}

// PutOriginalFenced is PutOriginalOrDuplicate for an import entry: the write is fenced by the job's lease (ErrLeaseLost).
func (s *Store) PutOriginalFenced(ctx context.Context, tenant, id string, v Visibility, media string, body io.Reader, f *LeaseFence) (*OriginalResult, error) {
	return s.putOriginal(ctx, tenant, id, v, media, body, f)
}

func (s *Store) putOriginal(ctx context.Context, tenant, id string, v Visibility, media string, body io.Reader, fence *LeaseFence) (*OriginalResult, error) {
	if s.Originals == nil {
		return nil, fail("NOT_CONFIGURED", "no original store is configured")
	}
	typ, ok := originalTypes[media]
	if !ok {
		return nil, fail("INVALID", "media type %s is not accepted", media)
	}
	var target *originalTarget
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		target, err = findForOriginal(ctx, tx, tenant, v, id, true)
		if err != nil {
			return err
		}
		// what can be refused without the digest is refused before the body is read (D77): up to 50 MiB are not taken in to be
		// turned away
		var status, source string
		if err := tx.QueryRow(ctx, `SELECT status, text_source FROM knowledge_documents WHERE id = $1`, target.id).Scan(&status, &source); err != nil {
			return err
		}
		var baseKind, baseScope string // D82: no original is stored into the personal base of a subject whose erasure is under way
		if err := tx.QueryRow(ctx, `SELECT kb.scope_kind, kb.scope_id FROM knowledge_documents d JOIN knowledge_bases kb ON kb.id = d.knowledge_base_id WHERE d.id = $1`, target.id).Scan(&baseKind, &baseScope); err != nil {
			return err
		}
		if baseKind == cmi.ScopeSubject {
			if err := barSubject(ctx, tx, baseScope); err != nil {
				return err
			}
		}
		if status == "duplicate" {
			return fail("CONFLICT", "version %s is a duplicate of another document of the base and takes no original; write a new version", target.id)
		}
		if _, convert := IngestExtension(media); convert && s.Conversion.Enabled && status != "pending" && !((status == "active" || status == "superseded") && source == "extracted") {
			return checkSourceTextUnchanged(target.id, status, source, false)
		}
		if _, convert := IngestExtension(media); status == "pending" && convert && !s.Conversion.Enabled {
			return fail("NOT_CONFIGURED", "originals are not converted on this service: version %s cannot take a PDF or Office file", target.id)
		}
		if _, convert := IngestExtension(media); status == "pending" && !convert && !isTextMedia(media) {
			return fail("CONFLICT", "version %s is waiting for the text of its original; send that file, or withdraw the version", target.id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var data []byte
	var sum string
	var n int64
	if bb, ok := body.(*BytesBody); ok { // bytes the caller holds already: no second copy of up to 50 MiB
		data, n = bb.B, int64(len(bb.B))
		h := sha256.Sum256(data)
		sum = "sha256:" + hex.EncodeToString(h[:])
	} else {
		h := sha256.New()
		var buf bytes.Buffer
		var err error
		if n, err = io.Copy(io.MultiWriter(&buf, h), io.LimitReader(body, typ.Max+1)); err != nil {
			return nil, fail("INVALID", "the body could not be read: %v", err)
		}
		data = buf.Bytes()
		sum = "sha256:" + hex.EncodeToString(h.Sum(nil))
	}
	if n == 0 || n > typ.Max {
		return nil, fail("INVALID", "original must be 1 byte to %d bytes", typ.Max)
	}
	key := originalObjectKey(target.tenant, target.id, target.version, NewUUID())
	if err := s.Originals.Put(ctx, key, data); err != nil {
		return nil, unavailable(err)
	}
	var out *cmi.Document
	var dup *cmi.DuplicateOf
	var staged []string
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		out, dup, staged = nil, nil, nil
		if err := bindView(ctx, tx, v); err != nil { // the answer carries the alias names the reader may read
			return err
		}
		if err := fence.holds(ctx, tx); err != nil {
			return err
		}
		var baseID, current string
		var erased bool
		err := tx.QueryRow(ctx, `SELECT d.knowledge_base_id::text, coalesce(d.original_key, ''), d.erasure_id IS NOT NULL FROM knowledge_documents d WHERE d.id = $1`, target.id).Scan(&baseID, &current, &erased)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail("NOT_FOUND", "document not found")
		}
		if err != nil {
			return err
		}
		// the base row lock serializes the quota check with the uploads and replacements of the base
		b, err := scanBaseRow(tx.QueryRow(ctx, `SELECT `+baseRowCols+` FROM knowledge_bases WHERE id = $1 FOR UPDATE`, baseID))
		if err != nil {
			return err
		}
		// the row is re-read under the lock: an erasure that began after the permission check is seen here
		var status, source, textSum, uri, contentSum string
		if err := tx.QueryRow(ctx, `SELECT coalesce(d.original_key, ''), d.erasure_id IS NOT NULL, d.status, d.text_source, coalesce(d.text_original_sha256, ''), d.uri, d.content_sha256 FROM knowledge_documents d WHERE d.id = $1 FOR UPDATE`, target.id).Scan(&current, &erased, &status, &source, &textSum, &uri, &contentSum); err != nil {
			return err
		}
		if status == "duplicate" && !erased {
			return fail("CONFLICT", "version %s is a duplicate of another document of the base and takes no original; write a new version", target.id)
		}
		// a version still waiting for its first text is not given an original that is not converted: nothing would ever
		// replace the placeholder and the version would stay pending for ever (D64)
		// a text file is its own text: a version that waits with its text supplied (an import entry) takes exactly that file
		ownText := status == "pending" && isTextMedia(media) && contentSum == sum
		if _, convert := IngestExtension(media); status == "pending" && !erased {
			switch {
			case convert && !s.Conversion.Enabled:
				return fail("NOT_CONFIGURED", "originals are not converted on this service: version %s cannot take a PDF or Office file", target.id)
			case !convert && isTextMedia(media) && !ownText:
				return fail("TEXT_MISMATCH", "version %s was written with its text, and the file is not that text: send the file the text came from, or write the version again", target.id)
			case !convert && !ownText:
				return fail("CONFLICT", "version %s is waiting for the text of its original; send that file, or withdraw the version", target.id)
			}
		}
		if erased {
			return fail("NOT_FOUND", "document not found")
		}
		// a version that is or was in force keeps its text (D77): a convertible original goes with a new version; a version
		// that holds extracted text takes no other original than the one its text came from, whether the service converts
		// now or not (a switch must not be a way round the rule)
		if _, convert := IngestExtension(media); convert {
			if s.Conversion.Enabled {
				if err := checkSourceTextUnchanged(target.id, status, source, textSum == sum); err != nil {
					return err
				}
			} else if source == "extracted" && textSum != sum {
				return fail("CONFLICT", "version %s holds the text of another original: write a new version (awaitsOriginal) and store the original with it", target.id)
			}
		}
		// the permission is decided again under the locks: the base may have been archived, or the caller may have
		// stopped managing it, since the first check
		if err := b.canWrite(ctx, tx, v, true); err != nil {
			if se, ok := err.(*Error); ok && (se.Code == "FORBIDDEN" || se.Code == "NOT_FOUND") {
				return fail("NOT_FOUND", "document not found")
			}
			return err
		}
		if current != target.key {
			return fail("CONFLICT", "the original of document %s changed while this one was being uploaded; send it again", target.id)
		}
		// the same bytes as a document of this base already holds: kept once (D81). Decided here, under the lock of the base that
		// serializes every upload into it, so that of two identical uploads at the same time one finds the other's committed original
		// and ends as its alias; and before the quota, because a duplicate takes nothing
		if dup, err = s.dedupeOriginal(ctx, tx, tenant, v, b, target.id, uri, status, media, sum); err != nil {
			return err
		}
		if dup != nil {
			out, err = scanDoc(tx.QueryRow(ctx, `SELECT `+docCols+` FROM knowledge_documents d JOIN sources s ON s.id = d.source_id WHERE d.id = $1`, target.id))
			return err
		}
		// this uri now has content of its own: if it was an alias it is not any more
		if _, err := tx.Exec(ctx, `DELETE FROM knowledge_aliases WHERE knowledge_base_id = $1 AND alias_uri = $2`, b.ID, uri); err != nil {
			return err
		}
		if err := s.checkOriginalQuota(ctx, tx, b, target.id, n); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE knowledge_documents SET original_key = $2, original_sha256 = $3, original_byte_size = $4, original_media_type = $5 WHERE id = $1`,
			target.id, key, sum, n, media); err != nil {
			return err
		}
		if err := Audit(ctx, tx, tenant, v.Subject, "knowledge.original", target.id, map[string]any{"bytes": n, "mediaType": media}); err != nil {
			return err
		}
		if ownText { // the text of the version is this file: it is in force from now (the trigger stamps in_force_since)
			var rev, chunks int
			if err := tx.QueryRow(ctx, `UPDATE knowledge_documents SET status = 'active', revision = revision + 1 WHERE id = $1 RETURNING revision, chunk_count`, target.id).Scan(&rev, &chunks); err != nil {
				return err
			}
			for i := 0; i < chunks; i++ { // the vectors follow through the projection, at the revision the version has now
				if _, err := tx.Exec(ctx, `INSERT INTO projection_events (tenant_id, kind, object_id, seq, version, action) VALUES ($1, 'chunk', $2, $3, $4, 'upsert')`, tenant, target.id, i, rev); err != nil {
					return err
				}
			}
		}
		if _, convert := IngestExtension(media); convert && s.Conversion.Enabled { // D63: a PDF or Office original is converted to text
			if staged, err = enqueueConversion(ctx, tx, tenant, target.id, v.Subject, media, key, sum, n); err != nil {
				return err
			}
		}
		out, err = scanDoc(tx.QueryRow(ctx, `SELECT `+docCols+` FROM knowledge_documents d JOIN sources s ON s.id = d.source_id WHERE d.id = $1`, target.id))
		return err
	})
	if err != nil {
		if derr := s.Originals.Delete(context.WithoutCancel(ctx), key); derr != nil && s.Log != nil {
			s.Log.Error("an uploaded original that was not recorded could not be deleted", "key", key, "error", derr)
		}
		return nil, err
	}
	if dup != nil { // the duplicate's bytes are not kept: the object written for this upload goes
		if derr := s.Originals.Delete(context.WithoutCancel(ctx), key); derr != nil && s.Log != nil {
			s.Log.Error("the object of a duplicate upload could not be deleted", "key", key, "error", derr)
		}
		return &OriginalResult{Document: out, Duplicate: dup}, nil
	}
	for _, k := range staged { // the text a given-up conversion had staged is plaintext too
		s.DeleteStaged(ctx, k)
	}
	if target.key != "" { // after the commit: the row no longer points to it
		if derr := s.Originals.Delete(context.WithoutCancel(ctx), target.key); derr != nil && s.Log != nil {
			s.Log.Error("a replaced original could not be deleted", "key", target.key, "error", derr)
		}
	}
	return &OriginalResult{Document: out}, nil
}

// dedupeOriginal ends the version as a duplicate when another document of the base already holds the original (D81), and says
// which. The caller holds the lock of the base and of the version. The rule:
//
//   - the version waits for its original (pending), and has none yet; a version that is in force never becomes a duplicate;
//   - its uri has no other version with content of its own: a uri that is a document is not turned into an alias, even by a new
//     version (an alias is a name without content of its own);
//   - some other uri of the base has a version that is current (active, superseded or pending, not erased, not withdrawn, and not
//     replaced by a newer version that has started) whose original has the same SHA-256, **that the uploader can read** (the whole
//     visibility predicate of the member routes: ACL, ceiling, excluded sources, the bases of the caller's scope) **and whose
//     sensitivity and ACL are exactly those of this version**. Otherwise the upload is a version like any other: no answer may name
//     a document the uploader cannot read, and nobody's content may be hidden behind a document their readers cannot see.
//
// The version then ends as 'duplicate': its chunks and queued projection events go, nothing is converted, it is not counted against
// the quota, and its uri is registered as an alias of the document that holds the bytes. A later upload with different bytes to the
// alias uri takes the alias away (PutOriginal) and is a document like any other.
func (s *Store) dedupeOriginal(ctx context.Context, tx pgx.Tx, tenant string, v Visibility, b *baseRow, docID, uri, status, media, sum string) (*cmi.DuplicateOf, error) {
	by := v.Subject
	_, convertible := IngestExtension(media)
	if status != "pending" || !(convertible || isTextMedia(media)) {
		return nil, nil
	}
	// a version that holds an original already is what aliases may point at: it never becomes an alias itself (no chain of aliases)
	var held bool
	if err := tx.QueryRow(ctx, `SELECT original_key IS NOT NULL FROM knowledge_documents WHERE id = $1`, docID).Scan(&held); err != nil || held {
		return nil, err
	}
	var own bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM knowledge_documents o WHERE o.knowledge_base_id = $1 AND o.uri = $2 AND o.id <> $3 AND o.erasure_id IS NULL
		AND o.status IN ('active', 'superseded', 'pending', 'expired'))`, b.ID, uri, docID).Scan(&own); err != nil || own {
		return nil, err
	}
	var canonID, canonURI string
	err := tx.QueryRow(ctx, `SELECT d.id::text, d.uri FROM knowledge_documents d JOIN sources s ON s.id = d.source_id, LATERAL (SELECT d.status, d.valid_until, d.sensitivity, d.acl_subjects, d.acl_roles) x, knowledge_documents t
		WHERE t.id = $5 AND d.knowledge_base_id = $6 AND d.original_sha256 = $7 AND d.uri <> $8 AND d.status IN ('active', 'superseded', 'pending')`+notReplacedSQL("d", "now()")+`
		  AND d.sensitivity = t.sensitivity AND d.acl_subjects @> t.acl_subjects AND d.acl_subjects <@ t.acl_subjects AND d.acl_roles @> t.acl_roles AND d.acl_roles <@ t.acl_roles`+
		memberDocSQL(v, true)+`
		ORDER BY d.created_at, d.id LIMIT 1`, v.Subject, rolesOrEmpty(v.Roles), rank(v.Ceiling), excluded(v), docID, b.ID, sum, uri).Scan(&canonID, &canonURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge_chunks WHERE document_id = $1`, docID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE projection_events SET processed_at = now(), processed_reason = 'duplicate' WHERE processed_at IS NULL AND kind = 'chunk' AND object_id = $1`, docID); err != nil {
		return nil, err
	}
	// an older alias at this uri may point to another document: the uri is a name of this one now
	if _, err := tx.Exec(ctx, `INSERT INTO knowledge_aliases (tenant_id, knowledge_base_id, alias_uri, document_id, duplicate_document_id, created_by)
		VALUES (current_tenant(), $1, $2, $3, $4, $5)
		ON CONFLICT (knowledge_base_id, alias_uri) DO UPDATE SET document_id = EXCLUDED.document_id, duplicate_document_id = EXCLUDED.duplicate_document_id, created_by = EXCLUDED.created_by, created_at = now()`,
		b.ID, uri, canonID, docID, by); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE knowledge_documents SET status = 'duplicate', in_force_since = NULL, revision = revision + 1 WHERE id = $1`, docID); err != nil {
		return nil, err
	}
	if err := Audit(ctx, tx, tenant, by, "knowledge.original.duplicate", docID, map[string]any{"duplicateOf": canonID, "uri": uri, "sha256": sum}); err != nil {
		return nil, err
	}
	return &cmi.DuplicateOf{DocumentID: canonID, URI: canonURI}, nil
}

// GetOriginal returns the stored file after checking that the caller can read the document and the digest. The object is
// streamed from the store into a temporary file while it is hashed (memory stays bounded however large it is), the digest
// and size are checked, and only then is the file handed to the caller to send. The temporary file is created in
// Store.TempDir (the operator's writable scratch space: the service's root file system is read-only) and unlinked at
// once, keeping the descriptor, so a crash or a forgotten Close leaves nothing in the directory.
func (s *Store) GetOriginal(ctx context.Context, tenant, id string, v Visibility) (*OriginalFile, error) {
	if s.Originals == nil {
		return nil, fail("NOT_CONFIGURED", "no original store is configured")
	}
	var t *originalTarget
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		v, err := bindDocView(ctx, tx, v, id, v.NamedOwner) // another member's base only by naming the member (D78)
		if err != nil {
			return err
		}
		t, err = findForOriginal(ctx, tx, tenant, v, id, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	if t.key == "" {
		return nil, fail("NOT_FOUND", "document has no original")
	}
	tmp, err := s.openVerified(ctx, t.id, t.key, t.size, t.sum)
	if err != nil {
		return nil, err
	}
	f := &OriginalFile{Body: tmp, Size: t.size, MediaType: "application/octet-stream", Name: "original-" + t.id[:8]}
	if typ, ok := originalTypes[t.media]; ok {
		f.MediaType = t.media
		f.Name += "." + typ.Ext
	}
	return f, nil
}

// openVerified streams the object into a temporary file while it is hashed (memory stays bounded however large it is),
// checks the size and the digest against what the row recorded, and returns the file positioned at its start. The temporary
// file is created in Store.TempDir and unlinked at once, keeping the descriptor, so a crash or a forgotten Close leaves
// nothing in the directory.
func (s *Store) openVerified(ctx context.Context, docID, key string, size int64, sum string) (*os.File, error) {
	var src io.ReadCloser
	var err error
	if o, ok := s.Originals.(originalOpener); ok {
		src, err = o.Open(ctx, key, size)
	} else {
		var data []byte
		if data, err = s.Originals.Get(ctx, key, size); err == nil {
			src = io.NopCloser(bytes.NewReader(data))
		}
	}
	if err != nil {
		return nil, unavailable(err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(s.TempDir, "cmi-original-*")
	if err != nil {
		if s.Log != nil {
			s.Log.Error("the temporary directory for downloads is not writable (set IDP_CMI_TEMP_DIR to a writable one)", "dir", s.TempDir, "error", err)
		}
		return nil, fmt.Errorf("a download needs a writable temporary directory: %w", err)
	}
	_ = os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, size+1))
	if err != nil {
		_ = tmp.Close()
		return nil, unavailable(err)
	}
	if n != size || "sha256:"+hex.EncodeToString(h.Sum(nil)) != sum {
		_ = tmp.Close()
		if s.Log != nil {
			s.Log.Error("a stored original does not match its recorded digest", "document", docID, "recordedBytes", size, "foundBytes", n)
		}
		return nil, fmt.Errorf("stored original of document %s does not match its recorded digest", docID)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	return tmp, nil
}

// deleteOriginals removes every stored object of the documents and clears the columns (the erasure domain originals,
// D20). It lists and deletes the whole prefix of each document, not only the key the row points to: an object whose
// delete failed after a replacement, or whose upload was never recorded, is found too (D54). The barrier of the erasure
// (erasure_id) keeps PutOriginal from recording a new key after it was set. Afterwards the prefixes are listed again and
// the columns checked; anything left fails the domain.
func (s *Store) deleteOriginals(ctx context.Context, tenant string, documentIDs []string) (int, error) {
	if len(documentIDs) == 0 {
		return 0, nil
	}
	var keys []string
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT current_tenant()::text`).Scan(&tenant); err != nil { // the prefixes carry the database's spelling
			return err
		}
		rows, err := tx.Query(ctx, `SELECT original_key FROM knowledge_documents WHERE id = ANY($1::uuid[]) AND original_key IS NOT NULL`, documentIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			keys = append(keys, key)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	if s.Originals == nil {
		if len(keys) > 0 {
			return 0, fail("NOT_CONFIGURED", "documents have originals but no original store is configured")
		}
		return 0, nil
	}
	seen := map[string]bool{}
	var all []string
	for _, k := range keys {
		if !seen[k] {
			seen[k] = true
			all = append(all, k)
		}
	}
	for _, id := range documentIDs {
		found, err := s.Originals.ListKeys(ctx, documentPrefix(tenant, id))
		if err != nil {
			return 0, err
		}
		for _, k := range found {
			if !seen[k] {
				seen[k] = true
				all = append(all, k)
			}
		}
	}
	for _, key := range all {
		if err := s.Originals.Delete(ctx, key); err != nil {
			return 0, err
		}
	}
	for _, id := range documentIDs {
		left, err := s.Originals.ListKeys(ctx, documentPrefix(tenant, id))
		if err != nil {
			return 0, err
		}
		if len(left) > 0 {
			return 0, fmt.Errorf("%d objects of document %s are still in the store after the erasure deleted them", len(left), id)
		}
	}
	n := 0
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_documents SET original_key = NULL, original_sha256 = NULL, original_byte_size = NULL, original_media_type = NULL WHERE id = ANY($1::uuid[]) AND original_key IS NOT NULL`, documentIDs)
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		var left int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_documents WHERE id = ANY($1::uuid[]) AND original_key IS NOT NULL`, documentIDs).Scan(&left); err != nil {
			return err
		}
		if left > 0 {
			return fmt.Errorf("%d documents still point to an original after the erasure deleted theirs", left)
		}
		return nil
	})
	return n, err
}
