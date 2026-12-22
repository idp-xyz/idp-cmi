package postgres

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/blob"
	"idp-cmi/internal/canonical"
	"idp-cmi/internal/cmi"
)

// Erased is the tombstone text that replaces purged plaintext.
const Erased = "[erased]"

// ErasureSelector says what to erase: any combination; the barrier catches every record and
// document that matches any part.
type ErasureSelector struct {
	RecordIDs   []string    `json:"recordIds,omitempty"`
	DocumentIDs []string    `json:"documentIds,omitempty"`
	Ref         string      `json:"ref,omitempty"`     // provenance reference of records
	Subject     string      `json:"subject,omitempty"` // records in that subject's scope, the documents of their personal knowledge base, and the owner fields that name them (D57). Never stored in the clear after the erasure is verified (D82)
	Entity      *cmi.Entity `json:"entity,omitempty"`  // records and documents referencing it
	Reason      string      `json:"reason,omitempty"`  // only kept as a digest (D82): a reason may name people
}

// Validate checks a selector.
func (s *ErasureSelector) Validate() error {
	if len(s.RecordIDs)+len(s.DocumentIDs) == 0 && s.Ref == "" && s.Subject == "" && s.Entity == nil {
		return errors.New("select something: recordIds, documentIds, ref, subject or entity")
	}
	if len(s.RecordIDs) > 1000 || len(s.DocumentIDs) > 1000 {
		return errors.New("at most 1000 ids per erasure")
	}
	for _, id := range append(append([]string{}, s.RecordIDs...), s.DocumentIDs...) {
		if !IsUUID(id) {
			return fmt.Errorf("%q is not an id", id)
		}
	}
	if s.Subject != "" {
		if err := ValidSubject(s.Subject); err != nil {
			return err
		}
	}
	if len(s.Ref) > 512 {
		return errors.New("ref is at most 512 characters")
	}
	if s.Entity != nil {
		if err := cmi.ValidateEntities([]cmi.Entity{*s.Entity}); err != nil {
			return err
		}
	}
	if strings.TrimSpace(s.Reason) == "" || len(s.Reason) > 500 {
		return errors.New("reason is required (at most 500 characters)")
	}
	return nil
}

// Domain is one purge domain's result.
type Domain struct {
	Status string    `json:"status"` // pending | done | failed
	Rows   int       `json:"rows"`
	At     time.Time `json:"at,omitzero"`
	Error  string    `json:"error,omitempty"`
}

// Domains the purge covers, in order.
var Domains = []string{"content", "vectors", "index", "entities", "packages", "audit", "originals", "idempotency", "verify"}

// Erasure is a request with its progress. It is also the kept record of the processing (D82): the requester and the approver, the
// digest of the reason, and a subject only as an HMAC under the tenant's key (it is not in this struct at all).
type Erasure struct {
	ID             string            `json:"erasureId"`
	RequestedBy    string            `json:"requestedBy"`
	ApprovedBy     string            `json:"approvedBy,omitempty"`
	ReasonSHA256   string            `json:"reasonSha256,omitempty"`
	Selector       ErasureSelector   `json:"selector"` // without the subject and the reason
	SubjectErasure bool              `json:"subjectErasure"`
	RecordIDs      []string          `json:"recordIds"`
	DocumentIDs    []string          `json:"documentIds"`
	Status         string            `json:"status"` // awaiting_approval | pending | running | verified | failed
	Domains        map[string]Domain `json:"domains"`
	Attempts       int               `json:"attempts"`
	CreatedAt      time.Time         `json:"createdAt"`
	UpdatedAt      time.Time         `json:"updatedAt"`

	subject string // the subject of a subject erasure, until it is verified; the purge selects by it

	// the domain that could not be done because the object store is away, and since when (zero: not waiting)
	waitingDomain string
	waitingSince  time.Time
}

// storedDomain is a Domain as the row keeps it: with the time since which the erasure has been waiting for the object store there. The
// interface does not show it; WaitingErasures counts it.
type storedDomain struct {
	Domain
	WaitingSince time.Time `json:"waitingSince,omitzero"`
}

// storedDomains is what the row's domains column holds.
func (e *Erasure) storedDomains() []byte {
	m := make(map[string]storedDomain, len(e.Domains))
	for k, d := range e.Domains {
		m[k] = storedDomain{Domain: d}
	}
	if d, ok := m[e.waitingDomain]; ok {
		d.WaitingSince = e.waitingSince
		m[e.waitingDomain] = d
	}
	raw, _ := json.Marshal(m)
	return raw
}

const erasureCols = `id::text, requested_by, coalesce(approved_by, ''), coalesce(reason_sha256, ''), selector, subject_hmac IS NOT NULL, coalesce(subject_plain, ''), record_ids::text[], document_ids::text[], status, domains, attempts, created_at, updated_at`

func scanErasure(row pgx.Row) (*Erasure, error) {
	var e Erasure
	var sel, dom []byte
	if err := row.Scan(&e.ID, &e.RequestedBy, &e.ApprovedBy, &e.ReasonSHA256, &sel, &e.SubjectErasure, &e.subject, &e.RecordIDs, &e.DocumentIDs, &e.Status, &dom, &e.Attempts, &e.CreatedAt, &e.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fail("NOT_FOUND", "erasure not found")
		}
		return nil, err
	}
	_ = json.Unmarshal(sel, &e.Selector)
	e.Domains = map[string]Domain{}
	var stored map[string]storedDomain
	_ = json.Unmarshal(dom, &stored)
	for k, d := range stored {
		e.Domains[k] = d.Domain
		if !d.WaitingSince.IsZero() {
			e.waitingDomain, e.waitingSince = k, d.WaitingSince
		}
	}
	for _, d := range Domains {
		if _, ok := e.Domains[d]; !ok {
			e.Domains[d] = Domain{Status: "pending"}
		}
	}
	return &e, nil
}

// marker is the name that replaces a subject (and the one who did something) in what an erasure keeps: the same in all of this
// erasure's rows, derived from the erasure and not from the subject, so it cannot be recomputed from a guessed name.
func (e *Erasure) marker() string { return "erased-" + e.ID[:8] }

// tenantKey returns the tenant's HMAC key; create makes it on first use. Without create, a tenant that has none yields nil.
func tenantKey(ctx context.Context, tx pgx.Tx, tenant string, create bool) ([]byte, error) {
	var key []byte
	err := tx.QueryRow(ctx, `SELECT key FROM tenant_keys`).Scan(&key)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) || !create {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tenant_keys (tenant_id, key) VALUES ($1, $2) ON CONFLICT DO NOTHING`, tenant, fresh); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT key FROM tenant_keys`).Scan(&key); err != nil {
		return nil, err
	}
	return key, nil
}

func hmacHex(key []byte, label, value string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(label + "\x00" + value))
	return hex.EncodeToString(m.Sum(nil))
}

// subjectUnderErasure reports whether an approved erasure of the subject is running (pending or running, D82): nothing is written into
// such a subject's scope or personal knowledge base. A tenant that has never made an erasure has no key and no erasure.
func subjectUnderErasure(ctx context.Context, tx pgx.Tx, subject string) (bool, error) {
	key, err := tenantKey(ctx, tx, "", false)
	if err != nil || key == nil {
		return false, err
	}
	var under bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erasures WHERE subject_hmac = $1 AND status IN ('pending', 'running'))`, hmacHex(key, "subject", subject)).Scan(&under)
	return under, err
}

// barSubject refuses a write about a subject whose erasure is under way: the error code SUBJECT_ERASING (409) is the one HOST matches on.
// A failed erasure bars nothing (it may wait for an operator): the purge looks again before it verifies.
func barSubject(ctx context.Context, tx pgx.Tx, subject string) error {
	under, err := subjectUnderErasure(ctx, tx, subject)
	if err != nil {
		return err
	}
	if under {
		return fail("SUBJECT_ERASING", "the subject is being erased: nothing is written about them or into their scope")
	}
	return nil
}

// selectTargets finds the records and documents a selector matches now, in the caller's transaction (RLS binds the tenant).
func selectTargets(ctx context.Context, tx pgx.Tx, sel ErasureSelector) (recordIDs, documentIDs []string, err error) {
	add := func(dst *[]string, q string, args ...any) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var x string
			if err := rows.Scan(&x); err != nil {
				return err
			}
			*dst = append(*dst, x)
		}
		return rows.Err()
	}
	if len(sel.RecordIDs) > 0 {
		if err := add(&recordIDs, `SELECT id::text FROM memory_records WHERE id = ANY($1::uuid[]) AND erasure_id IS NULL`, sel.RecordIDs); err != nil {
			return nil, nil, err
		}
	}
	if len(sel.DocumentIDs) > 0 {
		if err := add(&documentIDs, `SELECT id::text FROM knowledge_documents WHERE id = ANY($1::uuid[]) AND erasure_id IS NULL`, sel.DocumentIDs); err != nil {
			return nil, nil, err
		}
	}
	if sel.Ref != "" {
		if err := add(&recordIDs, `SELECT id::text FROM memory_records WHERE prov_ref = $1 AND erasure_id IS NULL`, sel.Ref); err != nil {
			return nil, nil, err
		}
	}
	if sel.Subject != "" {
		if err := add(&recordIDs, `SELECT id::text FROM memory_records WHERE scope_kind = 'subject' AND scope_id = $1 AND erasure_id IS NULL`, sel.Subject); err != nil {
			return nil, nil, err
		}
		if err := add(&documentIDs, `SELECT d.id::text FROM knowledge_documents d JOIN knowledge_bases kb ON kb.id = d.knowledge_base_id
			WHERE kb.scope_kind = 'subject' AND kb.scope_id = $1 AND d.erasure_id IS NULL`, sel.Subject); err != nil {
			return nil, nil, err
		}
	}
	if sel.Entity != nil {
		if err := add(&recordIDs, `SELECT object_id::text FROM entity_refs WHERE object_kind = 'memory' AND entity_type = $1 AND entity_id = $2`, sel.Entity.Type, sel.Entity.ID); err != nil {
			return nil, nil, err
		}
		if err := add(&documentIDs, `SELECT object_id::text FROM entity_refs WHERE object_kind = 'knowledge' AND entity_type = $1 AND entity_id = $2`, sel.Entity.Type, sel.Entity.ID); err != nil {
			return nil, nil, err
		}
	}
	if len(documentIDs) > 0 { // the version a duplicate upload ended as is a name of the content (its title, its uri): it goes with the document (D81)
		if err := add(&documentIDs, `SELECT a.duplicate_document_id::text FROM knowledge_aliases a JOIN knowledge_documents d ON d.id = a.duplicate_document_id
			WHERE a.document_id = ANY($1::uuid[]) AND d.erasure_id IS NULL`, documentIDs); err != nil {
			return nil, nil, err
		}
	}
	return unique(recordIDs), unique(documentIDs), nil
}

// setBarrier puts the targets under the erasure: from here no read path returns their plaintext. The caller's transaction.
func setBarrier(ctx context.Context, tx pgx.Tx, id, by string, recordIDs, documentIDs []string) error {
	if len(recordIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE memory_records SET erasure_id = $1, version = version + 1,
			status = CASE WHEN status = 'revoked' THEN status ELSE 'revoked' END, revoked_at = coalesce(revoked_at, now()), revoked_by = coalesce(revoked_by, $2), revoked_reason = coalesce(revoked_reason, 'erasure')
			WHERE id = ANY($3::uuid[]) AND erasure_id IS NULL`, id, by, recordIDs); err != nil {
			return err
		}
	}
	if len(documentIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE knowledge_documents SET erasure_id = $1, revision = revision + 1,
			status = CASE WHEN status = 'revoked' THEN status ELSE 'revoked' END, revoked_at = coalesce(revoked_at, now()), revoked_by = coalesce(revoked_by, $2), revoked_reason = coalesce(revoked_reason, 'erasure')
			WHERE id = ANY($3::uuid[]) AND erasure_id IS NULL`, id, by, documentIDs); err != nil {
			return err
		}
	}
	_, err := retireProjectionEvents(ctx, tx, recordIDs, documentIDs) // D79: same transaction as the barrier
	return err
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// RequestErasure records a request (D82). It does not take effect: the erasure waits in awaiting_approval for another eraser (see
// ApproveErasure), and only then are the targets selected and put under the barrier. It is idempotent: the same subject is one erasure
// whoever asks and however often (created is false and the existing erasure comes back, whatever its state), and so is the same
// Idempotency-Key from the same requester (the same key with another request is a CONFLICT). Nothing matching is not an error.
func (s *Store) RequestErasure(ctx context.Context, tenant string, sel ErasureSelector, by, idemKey string) (out *Erasure, created bool, err error) {
	if err := sel.Validate(); err != nil {
		return nil, false, fail("INVALID", "%s", err)
	}
	if !IdempotencyKeyRE.MatchString(idemKey) {
		return nil, false, fail("INVALID", "Idempotency-Key is required and must match %s", IdempotencyKeyRE.String())
	}
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		key, err := tenantKey(ctx, tx, tenant, true)
		if err != nil {
			return err
		}
		reqRaw, _ := json.Marshal(sel)
		reqH := hmacHex(key, "request", string(reqRaw))
		existingByKey := func() (*Erasure, error) {
			var prev, id string
			if err := tx.QueryRow(ctx, `SELECT id::text, request_hmac FROM erasures WHERE requested_by = $1 AND idem_key = $2`, by, idemKey).Scan(&id, &prev); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, nil
				}
				return nil, err
			}
			if prev != reqH {
				return nil, fail("CONFLICT", "Idempotency-Key %s was used for a different request", idemKey)
			}
			return scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
		}
		if out, err = existingByKey(); out != nil || err != nil {
			return err
		}
		var subjH, subjPlain any
		if sel.Subject != "" {
			subjH, subjPlain = hmacHex(key, "subject", sel.Subject), sel.Subject
		}
		stored := sel
		stored.Subject, stored.Reason = "", ""
		selRaw, _ := json.Marshal(stored)
		id := NewUUID()
		tag, err := tx.Exec(ctx, `INSERT INTO erasures (id, tenant_id, requested_by, reason, selector, status, subject_hmac, subject_plain, reason_sha256, idem_key, request_hmac)
			VALUES ($1, $2, $3, '', $4, 'awaiting_approval', $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING`, id, tenant, by, selRaw, subjH, subjPlain, sha256Hex(sel.Reason), idemKey, reqH)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // the same subject, or the same key, was recorded first
			if subjH != nil {
				out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE subject_hmac = $1 AND status <> 'failed'`, subjH))
				return err
			}
			if out, err = existingByKey(); out != nil || err != nil {
				return err
			}
			return fail("CONFLICT", "the request collided with another; repeat it")
		}
		created = true
		// the audit of the request names no content, no subject, no reason
		if err := Audit(ctx, tx, tenant, by, "erasure.request", id, map[string]any{"subjectErasure": sel.Subject != "", "reasonSha256": sha256Hex(sel.Reason)}); err != nil {
			return err
		}
		out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
		return err
	})
	return out, created && err == nil, err
}

// ApproveErasure is the second pair of eyes (D82): another eraser than the requester. The targets are selected and put under the
// barrier in this transaction and the erasure becomes pending; the purge is the Worker's (Purge). Approving an erasure that was
// already approved returns it as it is; the requester approving their own is a CONFLICT.
func (s *Store) ApproveErasure(ctx context.Context, tenant, id, by string) (*Erasure, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "erasure not found")
	}
	var out *Erasure
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var status, requester, subject string
		var selRaw []byte
		if err := tx.QueryRow(ctx, `SELECT status, requested_by, selector, coalesce(subject_plain, '') FROM erasures WHERE id = $1 FOR UPDATE`, id).Scan(&status, &requester, &selRaw, &subject); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fail("NOT_FOUND", "erasure not found")
			}
			return err
		}
		if status != "awaiting_approval" {
			var err error
			out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
			return err
		}
		if requester == by {
			return fail("CONFLICT", "an erasure is approved by another eraser than the one who requested it")
		}
		if subject != "" && subject == by {
			return fail("CONFLICT", "the subject of an erasure does not approve it")
		}
		var sel ErasureSelector
		_ = json.Unmarshal(selRaw, &sel)
		sel.Subject = subject
		recordIDs, documentIDs, err := selectTargets(ctx, tx, sel)
		if err != nil {
			return err
		}
		if err := setBarrier(ctx, tx, id, by, recordIDs, documentIDs); err != nil {
			return err
		}
		if subject != "" {
			// an earlier erasure of this subject that failed for good left its targets under its barrier, and its originals may still be
			// in the store: this one takes them over, so that it finishes what that one did not (D82)
			for _, q := range []struct {
				sql string
				dst *[]string
			}{
				{`SELECT m.id::text FROM memory_records m JOIN erasures f ON f.id = m.erasure_id WHERE f.status = 'failed' AND f.id <> $1 AND f.subject_hmac = (SELECT subject_hmac FROM erasures WHERE id = $1)`, &recordIDs},
				{`SELECT d.id::text FROM knowledge_documents d JOIN erasures f ON f.id = d.erasure_id WHERE f.status = 'failed' AND f.id <> $1 AND f.subject_hmac = (SELECT subject_hmac FROM erasures WHERE id = $1)`, &documentIDs},
			} {
				rows, err := tx.Query(ctx, q.sql, id)
				if err != nil {
					return err
				}
				for rows.Next() {
					var x string
					if err := rows.Scan(&x); err != nil {
						rows.Close()
						return err
					}
					*q.dst = append(*q.dst, x)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			}
			recordIDs, documentIDs = unique(recordIDs), unique(documentIDs)
		}
		if _, err := tx.Exec(ctx, `UPDATE erasures SET status = 'pending', approved_by = $2, approved_at = now(), record_ids = $3::uuid[], document_ids = $4::uuid[], updated_at = now() WHERE id = $1`,
			id, by, orEmpty(recordIDs), orEmpty(documentIDs)); err != nil {
			return err
		}
		if err := Audit(ctx, tx, tenant, by, "erasure.approve", id, map[string]any{"records": len(recordIDs), "documents": len(documentIDs), "requestedBy": requester}); err != nil {
			return err
		}
		out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
		return err
	})
	return out, err
}

// EraseNow is an erasure that needs no second pair of eyes because the caller is entitled to it as the owner of the thing erased: the
// member deleting their own memory, HOST removing what a deleted session wrote (D82). It selects the targets, sets the barrier and
// records the erasure as approved by the same caller in one transaction; nil when nothing matched (no record is made). Purging is the
// caller's next step (PurgeErasure) or the Worker's.
func (s *Store) EraseNow(ctx context.Context, tenant string, sel ErasureSelector, by string) (*Erasure, error) {
	if sel.Subject != "" {
		return nil, fail("INVALID", "a subject erasure needs two erasers")
	}
	if err := sel.Validate(); err != nil {
		return nil, fail("INVALID", "%s", err)
	}
	var out *Erasure
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		recordIDs, documentIDs, err := selectTargets(ctx, tx, sel)
		if err != nil {
			return err
		}
		if len(recordIDs)+len(documentIDs) == 0 {
			return nil
		}
		id := NewUUID()
		if err := setBarrier(ctx, tx, id, by, recordIDs, documentIDs); err != nil {
			return err
		}
		stored := sel
		stored.Reason = ""
		selRaw, _ := json.Marshal(stored)
		if _, err := tx.Exec(ctx, `INSERT INTO erasures (id, tenant_id, requested_by, reason, selector, record_ids, document_ids, status, approved_by, approved_at, reason_sha256)
			VALUES ($1, $2, $3, '', $4, $5::uuid[], $6::uuid[], 'pending', $3, now(), $7)`, id, tenant, by, selRaw, recordIDs, orEmpty(documentIDs), sha256Hex(sel.Reason)); err != nil {
			return err
		}
		if err := Audit(ctx, tx, tenant, by, "erasure.request", id, map[string]any{"records": len(recordIDs), "documents": len(documentIDs), "reasonSha256": sha256Hex(sel.Reason), "direct": true}); err != nil {
			return err
		}
		out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
		return err
	})
	return out, err
}

// ValidSubject says a string can be the subject of an erasure, by the one rule every component of the platform applies (D82): not empty after
// trimming Unicode white space, not exactly (none) or [erased], no prefix erased- or deleted- in any case, valid UTF-8 without a control rune
// (C0, DEL, C1), at most 512 runes.
func ValidSubject(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("a subject is valid UTF-8")
	}
	low := strings.ToLower(s)
	if strings.TrimSpace(s) == "" || s == "(none)" || s == "[erased]" || strings.HasPrefix(low, "erased-") || strings.HasPrefix(low, "deleted-") {
		return errors.New("that is not a subject")
	}
	if utf8.RuneCountInString(s) > 512 {
		return errors.New("a subject is at most 512 characters")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return errors.New("a subject has no control characters")
		}
	}
	return nil
}

// PurgeErasure runs the purge of one erasure now.
// When the worker (or another request) holds the erasure it is left as it stands, pending or running: the caller polls (D82).
func (s *Store) PurgeErasure(ctx context.Context, tenant, id string) error {
	_, err := s.purgeOne(ctx, tenant, id, 5)
	return err
}

// retireProjectionEvents marks as processed, with the reason erased, every unprocessed projection event of the records and documents
// (chunk events are keyed by document id, memory events by record id), in the caller's transaction and tenant (D79). Events hold
// ids only; retiring them keeps the backlog and the projection lag from counting work that would end in a skip. Idempotent.
func retireProjectionEvents(ctx context.Context, tx pgx.Tx, recordIDs, documentIDs []string) (int, error) {
	if len(recordIDs)+len(documentIDs) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE projection_events SET processed_at = now(), processed_reason = 'erased'
		WHERE processed_at IS NULL AND ((kind = 'memory' AND object_id = ANY($1::uuid[])) OR (kind = 'chunk' AND object_id = ANY($2::uuid[])))`, recordIDs, documentIDs)
	return int(tag.RowsAffected()), err
}

func unique(xs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// GetErasure returns one erasure with its progress.
func (s *Store) GetErasure(ctx context.Context, tenant, id string) (*Erasure, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "erasure not found")
	}
	var out *Erasure
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
		return err
	})
	return out, err
}

// ListErasures returns a tenant's erasures, newest first.
func (s *Store) ListErasures(ctx context.Context, tenant string, limit int) ([]Erasure, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out := []Erasure{}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+erasureCols+` FROM erasures ORDER BY created_at DESC LIMIT $1`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanErasure(rows)
			if err != nil {
				return err
			}
			out = append(out, *e)
		}
		return rows.Err()
	})
	return out, err
}

// PurgeAll runs Purge for every tenant.
func (s *Store) PurgeAll(ctx context.Context, maxAttempts int) (int, error) {
	tenants, err := s.ListTenants(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, t := range tenants { // a tenant whose erasures cannot be worked does not stop the tenants after it
		k, err := s.Purge(ctx, t, maxAttempts)
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", t, err))
		}
		n += k
	}
	return n, errors.Join(errs...)
}

// Purge works the erasures of a tenant that are waiting (pending, after their backoff) or whose worker is gone (running with a lease that ran
// out), domain by domain, each in its own transaction so a failure leaves the finished domains done. Returns how many erasures it took up.
func (s *Store) Purge(ctx context.Context, tenant string, maxAttempts int) (int, error) {
	var ids []string
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM erasures WHERE ((status = 'pending' AND (attempts = 0 OR updated_at <= now() - ($1::bigint * attempts * interval '1 microsecond')))
			OR (status = 'running' AND (lease_until IS NULL OR lease_until < now()))) ORDER BY created_at LIMIT 20`, s.RetryBackoff.Microseconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	// one erasure that cannot be worked (an error of the database, not a failed domain) does not stop the ones behind it: its error is
	// returned at the end, with the others', and the next round tries it again
	var errs []error
	taken := 0
	for _, id := range ids {
		ok, err := s.purgeOne(ctx, tenant, id, maxAttempts)
		if ok {
			taken++
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("erasure %s: %w", id, err))
		}
	}
	return taken, errors.Join(errs...)
}

// errLeaseLost says the worker no longer owns the erasure it was working: whoever took it over writes from here on, this one writes nothing.
var errLeaseLost = errors.New("the erasure is no longer this worker's")

func (s *Store) erasureLease() time.Duration {
	if s.ErasureLease > 0 {
		return s.ErasureLease
	}
	return 10 * time.Minute
}

// claimErasure takes the erasure for one worker: pending, or running under a lease that ran out. It is one statement that skips a row another
// transaction holds, so two workers (the background one and a request's) never take the same erasure. Taking does not count an attempt: only a
// failure does.
func (s *Store) claimErasure(ctx context.Context, tenant, id string) (token string, attempts int, ok bool, err error) {
	token = NewUUID()
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `UPDATE erasures SET status = 'running', lease_until = now() + $2::bigint * interval '1 microsecond', lease_token = $3::uuid, updated_at = now()
			WHERE id = (SELECT id FROM erasures WHERE id = $1 AND (status = 'pending' OR (status = 'running' AND (lease_until IS NULL OR lease_until < now()))) FOR UPDATE SKIP LOCKED)
			RETURNING attempts`, id, s.erasureLease().Microseconds(), token).Scan(&attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		ok = err == nil
		return err
	})
	return token, attempts, ok, err
}

// leaseHeld fails with errLeaseLost unless the worker still owns the erasure (and keeps the row until the transaction ends).
func leaseHeld(ctx context.Context, tx pgx.Tx, id, token string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM erasures WHERE id = $1 AND lease_token = $2::uuid AND status = 'running' FOR SHARE`, id, token).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return errLeaseLost
	}
	return err
}

// purgeOne claims the erasure and works it; ok is false when someone else holds it (the caller polls). Every write is fenced by the lease; the
// lease is renewed between the domains; an attempt is counted only when it really fails, not when it is stopped, loses its lease or ends in the
// re-check that the subject has nothing left (D82).
func (s *Store) purgeOne(ctx context.Context, tenant, id string, maxAttempts int) (ok bool, err error) {
	token, attempts, ok, err := s.claimErasure(ctx, tenant, id)
	if err != nil || !ok {
		return false, err
	}
	// finish ends the claim in one transaction: the row is read FOR UPDATE under the lease, and nothing is written if the lease is gone
	finish := func(ctx context.Context, f func(tx pgx.Tx, attempts int) error) error {
		return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			var n int
			if err := tx.QueryRow(ctx, `SELECT attempts FROM erasures WHERE id = $1 AND lease_token = $2::uuid AND status = 'running' FOR UPDATE`, id, token).Scan(&n); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil // lost the lease: whoever has it now decides
				}
				return err
			}
			return f(tx, n)
		})
	}
	release := func(ctx context.Context) error { // stopped, not failed: back to pending with the attempts as they were
		return finish(ctx, func(tx pgx.Tx, _ int) error {
			_, err := tx.Exec(ctx, `UPDATE erasures SET status = 'pending', lease_until = NULL, lease_token = NULL, updated_at = now() WHERE id = $1`, id)
			return err
		})
	}
	if attempts >= maxAttempts { // not final but with no attempt left (an older build left it so): it is failed, and holds nothing
		return true, finish(ctx, func(tx pgx.Tx, n int) error {
			if _, err := tx.Exec(ctx, `UPDATE erasures SET status = 'failed', subject_plain = NULL, lease_until = NULL, lease_token = NULL, updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
			return Audit(ctx, tx, tenant, "idp-cmi/erasure", "erasure.failed", id, map[string]any{"attempts": n})
		})
	}
	e, err := s.GetErasure(ctx, tenant, id)
	if err != nil {
		return true, err
	}
	failed, transient := false, false
	var cause error
	saveDomains := func() (lost bool, err error) {
		raw := e.storedDomains()
		err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE erasures SET domains = $2, lease_until = now() + $4::bigint * interval '1 microsecond', updated_at = now() WHERE id = $1 AND lease_token = $3::uuid AND status = 'running'`,
				id, raw, token, s.erasureLease().Microseconds())
			lost = err == nil && tag.RowsAffected() == 0
			return err
		})
		return lost, err
	}
	for _, domain := range Domains {
		if domain == "verify" { // after the others, and after the look for what came late: below
			continue
		}
		if d := e.Domains[domain]; d.Status == "done" {
			continue
		}
		rows, derr := s.purgeDomain(ctx, tenant, domain, e, token)
		if errors.Is(derr, errLeaseLost) {
			return true, nil
		}
		if derr != nil && ctx.Err() != nil { // stopped (a restart, a cancelled request): not a failure of the domain, not an attempt
			return true, release(context.WithoutCancel(ctx))
		}
		d := Domain{Status: "done", Rows: rows, At: s.now().UTC()}
		if derr != nil {
			d = Domain{Status: "failed", At: s.now().UTC(), Error: derr.Error()}
			failed, transient, cause = true, blob.Transient(derr), derr
		}
		switch {
		case !transient:
			e.waitingDomain, e.waitingSince = "", time.Time{}
		case e.waitingSince.IsZero():
			e.waitingDomain, e.waitingSince = domain, time.Now().UTC()
		default: // it was waiting already: the time goes on
			e.waitingDomain = domain
		}
		e.Domains[domain] = d
		if lost, err := saveDomains(); err != nil {
			return true, err
		} else if lost {
			return true, nil
		}
		if failed {
			break
		}
	}
	if !failed && e.subject != "" {
		// what the purge took up is done. Before "verified" a last look: first for what came late (it goes round again, and that is no attempt),
		// then over every table of the catalog for the subject's name (D82). The second is the check of the whole, and a table it names is a
		// failure like any other
		var stray int
		if err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM memory_records WHERE scope_kind = 'subject' AND scope_id = $1 AND erasure_id IS NULL)
				+ (SELECT count(*) FROM knowledge_bases WHERE scope_kind = 'subject' AND scope_id = $1)`, e.subject).Scan(&stray)
		}); err != nil {
			return true, err
		}
		if stray == 0 {
			verr := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
				if err := leaseHeld(ctx, tx, id, token); err != nil {
					return err
				}
				return verifySubjectGone(ctx, tx, e.subject)
			})
			if errors.Is(verr, errLeaseLost) {
				return true, nil
			}
			if verr != nil && ctx.Err() != nil {
				return true, release(context.WithoutCancel(ctx))
			}
			d := Domain{Status: "done", At: s.now().UTC()}
			if verr != nil {
				d = Domain{Status: "failed", At: s.now().UTC(), Error: verr.Error()}
				failed, cause = true, verr
			}
			e.Domains["verify"] = d
			if lost, err := saveDomains(); err != nil {
				return true, err
			} else if lost {
				return true, nil
			}
		}
	}
	if transient {
		s.warnWaiting(id, e.waitingSince, cause)
		// the object store is away or overloaded: that is not a failed attempt. The erasure goes back to pending and the worker tries again on
		// its next round - however long the store is away (D54)
		return true, release(ctx)
	}
	return true, finish(ctx, func(tx pgx.Tx, n int) error {
		if !failed && e.subject != "" {
			// "verified" means none of the subject's content is left. A memory or a personal document that came while the purge ran (a write
			// that began before the barrier, or one a failed erasure let through), or a personal base that still names the subject, is under
			// no erasure yet: the domains run again over it, and that is not an attempt (D82)
			var stray int
			if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM memory_records WHERE scope_kind = 'subject' AND scope_id = $1 AND erasure_id IS NULL)
				+ (SELECT count(*) FROM knowledge_bases WHERE scope_kind = 'subject' AND scope_id = $1)`, e.subject).Scan(&stray); err != nil {
				return err
			}
			if stray > 0 {
				_, err := tx.Exec(ctx, `UPDATE erasures SET status = 'pending', domains = '{}', lease_until = NULL, lease_token = NULL, updated_at = now() WHERE id = $1`, id)
				return err
			}
		}
		if !failed {
			if _, err := tx.Exec(ctx, `UPDATE erasures SET status = 'verified', subject_plain = NULL, lease_until = NULL, lease_token = NULL, updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
			return Audit(ctx, tx, tenant, "idp-cmi/erasure", "erasure.verified", id, map[string]any{"records": len(e.RecordIDs), "documents": len(e.DocumentIDs)})
		}
		// a real failure counts, decided on the value in the row and not on the copy this worker read: failed is for good at the last attempt
		// and not one later, and keeps no subject in the clear; before that the erasure is retrying, which is pending
		n++
		if n >= maxAttempts {
			if _, err := tx.Exec(ctx, `UPDATE erasures SET status = 'failed', attempts = $2, subject_plain = NULL, lease_until = NULL, lease_token = NULL, updated_at = now() WHERE id = $1`, id, n); err != nil {
				return err
			}
			return Audit(ctx, tx, tenant, "idp-cmi/erasure", "erasure.failed", id, map[string]any{"records": len(e.RecordIDs), "documents": len(e.DocumentIDs), "attempts": n})
		}
		_, err := tx.Exec(ctx, `UPDATE erasures SET status = 'pending', attempts = $2, lease_until = NULL, lease_token = NULL, updated_at = now() WHERE id = $1`, id, n)
		return err
	})
}

// purgeDomain erases one domain for the erasure's targets; returns rows affected.
func (s *Store) purgeDomain(ctx context.Context, tenant, domain string, e *Erasure, token string) (int, error) {
	if domain == "originals" {
		if err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error { return leaseHeld(ctx, tx, e.ID, token) }); err != nil {
			return 0, err
		}
		n, err := s.deleteOriginals(ctx, tenant, e.DocumentIDs)
		if err != nil {
			return n, err
		}
		if e.subject != "" { // the archives of the importer's jobs (D81)
			m, err := s.deleteImportRecords(ctx, tenant)
			return n + m, err
		}
		return n, nil
	}
	n := 0
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := leaseHeld(ctx, tx, e.ID, token); err != nil { // a worker that lost the lease writes nothing
			return err
		}
		count := func(q string, args ...any) error {
			tag, err := tx.Exec(ctx, q, args...)
			if err != nil {
				return err
			}
			n += int(tag.RowsAffected())
			return nil
		}
		switch domain {
		case "content":
			if e.subject != "" {
				// what was written into the subject's scope after the barrier (or in flight when it was set) is selected again by the
				// subject, now: it goes under this erasure too (D82)
				if err := s.claimSubjectMemories(ctx, tx, e); err != nil {
					return err
				}
			}
			if err := count(`UPDATE memory_records SET content = $2, structured = NULL, tags = '{}', prov_ref = $2 WHERE id = ANY($1::uuid[])`, e.RecordIDs, Erased); err != nil {
				return err
			}
			if e.subject != "" {
				if err := s.scrubSubjectNames(ctx, tx, e, count); err != nil {
					return err
				}
			}
			var baseIDs []string
			if e.subject != "" {
				rows, err := tx.Query(ctx, `SELECT id::text FROM knowledge_bases WHERE scope_kind = 'subject' AND scope_id = $1`, e.subject)
				if err != nil {
					return err
				}
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err != nil {
						rows.Close()
						return err
					}
					baseIDs = append(baseIDs, id)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
				if err := s.claimPersonalDocuments(ctx, tx, e); err != nil {
					return err
				}
				// a document the subject withdrew names them as the one who did
				if err := count(`UPDATE knowledge_documents SET revoked_by = $2 WHERE revoked_by = $1`, e.subject, Erased); err != nil {
					return err
				}
				// the owner field of any document that names the subject
				if err := count(`UPDATE knowledge_documents SET owner = '' WHERE owner = $1`, e.subject); err != nil {
					return err
				}
				// what the subject wrote in reports (the words, who) and when resolving them (who, the note): a placeholder stays (D81)
				if err := count(`UPDATE knowledge_reports SET text = $2, where_text = '', reported_by = $2 WHERE reported_by = $1`, e.subject, Erased); err != nil {
					return err
				}
				if err := count(`UPDATE knowledge_reports SET resolved_by = $2, note = '' WHERE resolved_by = $1`, e.subject, Erased); err != nil {
					return err
				}
				// the jobs that expanded archives for the subject: their entries (the file names) go, the job is ended and anonymous
				// until the originals domain has deleted its archive
				if err := func() error { k, err := anonymizeImportsOf(ctx, tx, e.subject); n += k; return err }(); err != nil {
					return err
				}
				// the personal base itself names the subject (its scope, and its name is a slug of the subject): it is renamed
				// to something derived from its id and closed. A member who is still around gets a new base on their next upload
				if err := count(`UPDATE knowledge_bases SET name = 'personal-erased-' || substr(replace(id::text, '-', ''), 1, 12), scope_id = 'erased-' || id::text,
					display_name = 'Erased', manager_subjects = '{}', created_by = $2, status = 'archived' WHERE id = ANY($1::uuid[])`, baseIDs, Erased); err != nil {
					return err
				}
			}
			// the conversions of the documents (their notices quote the document, their staged text is an object under the
			// document's prefix, which the originals domain sweeps) and the tickets that were presented for them (D69)
			if err := count(`DELETE FROM knowledge_conversions WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs); err != nil {
				return err
			}
			// the reports against the documents, their aliases, and the names of their files in import records (D81)
			if err := count(`DELETE FROM knowledge_reports WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs); err != nil {
				return err
			}
			if err := count(`DELETE FROM knowledge_aliases WHERE document_id = ANY($1::uuid[]) OR duplicate_document_id = ANY($1::uuid[])`, e.DocumentIDs); err != nil {
				return err
			}
			if err := count(`UPDATE knowledge_import_entries SET path = $2, uri = '', duplicate_of_uri = '' WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs, Erased); err != nil {
				return err
			}
			if err := count(`UPDATE knowledge_import_entries SET duplicate_of_uri = '' WHERE duplicate_of_id = ANY($1::uuid[])`, e.DocumentIDs); err != nil {
				return err
			}
			if err := count(`DELETE FROM knowledge_ticket_uses WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs); err != nil {
				return err
			}
			if err := count(`UPDATE knowledge_documents SET title = $2, owner = '' WHERE id = ANY($1::uuid[])`, e.DocumentIDs, Erased); err != nil {
				return err
			}
			// a document of a personal base keeps no path the member chose (it may say what the document is about): the uri
			// becomes kb://<base>/erased-<id>, and the maker's name goes
			if err := count(`UPDATE knowledge_documents d SET uri = 'kb://' || kb.name || '/erased-' || d.id::text, created_by = $2
				FROM knowledge_bases kb WHERE kb.id = d.knowledge_base_id AND kb.scope_kind = 'subject' AND d.id = ANY($1::uuid[])`, e.DocumentIDs, Erased); err != nil {
				return err
			}
			if err := count(`UPDATE knowledge_chunks SET content = $2, index_text = $2, heading_path = '', table_name = '', sheet = '', cell_range = '' WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs, Erased); err != nil {
				return err
			}
			var left int
			if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM knowledge_conversions WHERE document_id = ANY($1::uuid[])) + (SELECT count(*) FROM knowledge_ticket_uses WHERE document_id = ANY($1::uuid[]))`, e.DocumentIDs).Scan(&left); err != nil {
				return err
			}
			if left > 0 { // a conversion that was queued after the barrier cannot happen (the document is revoked), but "verified" means gone
				return fmt.Errorf("%d conversion jobs or tickets of the erased documents are still there", left)
			}
			return s.verifyPersonalErased(ctx, tx, e, baseIDs)
		case "vectors":
			// an event a writer queued between the barrier and now (D79): retired too, so none waits behind the embedder
			if _, err := retireProjectionEvents(ctx, tx, e.RecordIDs, e.DocumentIDs); err != nil {
				return err
			}
			if err := count(`UPDATE memory_records SET embedding = NULL, embedding_model = 'erased' WHERE id = ANY($1::uuid[])`, e.RecordIDs); err != nil {
				return err
			}
			return count(`UPDATE knowledge_chunks SET embedding = NULL, embedding_model = 'erased' WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs)
		case "index":
			if err := count(`UPDATE memory_records SET search = ''::tsvector WHERE id = ANY($1::uuid[])`, e.RecordIDs); err != nil {
				return err
			}
			return count(`UPDATE knowledge_chunks SET search = ''::tsvector WHERE document_id = ANY($1::uuid[])`, e.DocumentIDs)
		case "entities":
			return count(`DELETE FROM entity_refs WHERE (object_kind = 'memory' AND object_id = ANY($1::uuid[])) OR (object_kind = 'knowledge' AND object_id = ANY($2::uuid[]))`, e.RecordIDs, e.DocumentIDs)
		case "packages":
			if err := s.redactPackages(ctx, tx, e, &n); err != nil {
				return err
			}
			if e.subject != "" {
				return s.redactSubjectPackages(ctx, tx, e, &n)
			}
			return nil
		case "audit":
			// audit rows keep action, time and ids; the detail that may carry content is reduced
			if err := count(`UPDATE audit_events SET detail = jsonb_build_object('erased', true, 'erasureId', $2::text) WHERE resource_id = ANY($1::text[]) AND (action IN ('memory.create', 'knowledge.create', 'knowledge.original.duplicate') OR action LIKE 'knowledge.ingest.%')`,
				append(append([]string{}, e.RecordIDs...), e.DocumentIDs...), e.ID); err != nil {
				return err
			}
			if e.subject != "" { // the subject's own words (the reason of a share, a transition, a withdrawal) go, and the subject column names the marker, not the person (D82)
				if err := count(`UPDATE audit_events SET detail = detail - 'reason' WHERE subject = $1 AND detail->'reason' IS NOT NULL AND action IN ('memory.share', 'memory.transition', 'knowledge.revoke', 'memory.revoke', 'memory.revoke_own')`, e.subject); err != nil {
					return err
				}
				// every place an audit row names the subject: the subject column, the resource (a read of their memory scope has the subject as its
				// resource, and a unit or scope reference has the form kind:id), and any exact string in the detail (a longer string that merely holds
				// the subject is not the subject). The processing records, erasure.*, keep their names: who asked and who approved (supplement four)
				if err := count(`UPDATE audit_events SET subject = $2 WHERE subject = $1 AND (action NOT LIKE 'erasure.%' OR detail ->> 'direct' = 'true')`, e.subject, e.marker()); err != nil {
					return err
				}
				if err := count(`UPDATE audit_events SET resource_id = $2 WHERE (resource_id = $1 OR resource_id = 'subject:' || $1) AND (action NOT LIKE 'erasure.%' OR detail ->> 'direct' = 'true')`, e.subject, e.marker()); err != nil {
					return err
				}
				return count(`UPDATE audit_events SET detail = replace(detail::text, '"' || $1::text || '"', '"' || $2::text || '"')::jsonb WHERE detail IS NOT NULL AND (action NOT LIKE 'erasure.%' OR detail ->> 'direct' = 'true') AND position('"' || $1::text || '"' in detail::text) > 0`, jsonEscaped(e.subject), e.marker())
			}
			return nil
		case "idempotency":
			// a write's recorded answer repeats what was written, and the key row names who wrote (D19): the subject's rows, and the
			// answers that carry the subject or an erased record's id, go (D82). Their request digests would confirm a guessed content.
			ids := append(append([]string{}, e.RecordIDs...), e.DocumentIDs...)
			return count(`DELETE FROM idempotency_keys WHERE ($1 <> '' AND (subject = $1 OR position($1 in response::text) > 0))
				OR EXISTS (SELECT 1 FROM unnest($2::text[]) x WHERE position(x in response::text) > 0)`, e.subject, ids)
		}
		return fmt.Errorf("unknown domain %s", domain)
	})
	return n, err
}

// claimPersonalDocuments puts under the erasure's barrier the documents that reached the subject's personal base after the
// request was made, and records them with the erasure so every later domain covers them.
func (s *Store) claimPersonalDocuments(ctx context.Context, tx pgx.Tx, e *Erasure) error {
	rows, err := tx.Query(ctx, `UPDATE knowledge_documents d SET erasure_id = $1, revision = d.revision + 1, status = 'revoked',
		revoked_at = coalesce(d.revoked_at, now()), revoked_by = coalesce(d.revoked_by, $2), revoked_reason = coalesce(d.revoked_reason, 'erasure')
		FROM knowledge_bases kb WHERE kb.id = d.knowledge_base_id AND kb.scope_kind = 'subject' AND kb.scope_id = $3 AND d.erasure_id IS NULL
		RETURNING d.id::text`, e.ID, e.RequestedBy, e.subject)
	if err != nil {
		return err
	}
	var late []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		late = append(late, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(late) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE erasures SET document_ids = document_ids || $2::uuid[] WHERE id = $1`, e.ID, late); err != nil {
		return err
	}
	e.DocumentIDs = append(e.DocumentIDs, late...)
	return nil
}

// verifyPersonalErased fails the content domain while any document of the subject's personal base is not under the
// erasure or any of its chunks still holds text: "verified" means they are gone.
func (s *Store) verifyPersonalErased(ctx context.Context, tx pgx.Tx, e *Erasure, baseIDs []string) error {
	if e.subject == "" {
		return nil
	}
	var open, text int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE d.erasure_id IS NULL), count(c.document_id) FILTER (WHERE c.content <> $2 OR c.index_text <> $2)
		FROM knowledge_documents d JOIN knowledge_bases kb ON kb.id = d.knowledge_base_id LEFT JOIN knowledge_chunks c ON c.document_id = d.id
		WHERE kb.id = ANY($1::uuid[])`, baseIDs, Erased).Scan(&open, &text); err != nil {
		return err
	}
	if open > 0 || text > 0 {
		return fmt.Errorf("the personal knowledge base of the subject still holds %d documents outside the erasure and %d chunks with text", open, text)
	}
	return nil
}

// redactSubjectPackages is for the erasure of a subject (D57): the packages they asked for keep neither the question nor
// who asked. The query and purpose become the tombstone, requestedBy (and the scope that names them) a marker that is the
// same in all of this erasure's packages and is derived from the erasure, not from the subject, so it cannot be
// recomputed from a guessed name. What the packages cited is redacted by redactPackages when it is theirs to erase.
func (s *Store) redactSubjectPackages(ctx context.Context, tx pgx.Tx, e *Erasure, n *int) error {
	marker := "erased-" + e.ID[:8]
	rows, err := tx.Query(ctx, `SELECT id::text, document FROM context_packages WHERE requested_by = $1`, e.subject)
	if err != nil {
		return err
	}
	type pkg struct{ id, doc string }
	var pkgs []pkg
	for rows.Next() {
		var p pkg
		if err := rows.Scan(&p.id, &p.doc); err != nil {
			rows.Close()
			return err
		}
		pkgs = append(pkgs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rescope := func(m map[string]any) {
		if sc, ok := m["scope"].(map[string]any); ok && sc["id"] == e.subject {
			sc["id"] = marker
		}
	}
	for _, p := range pkgs {
		var doc map[string]any
		if err := json.Unmarshal([]byte(p.doc), &doc); err != nil {
			return err
		}
		doc["query"], doc["requestedBy"] = Erased, marker
		if _, ok := doc["purpose"]; ok {
			doc["purpose"] = Erased
		}
		eraseSought(doc) // D82: what a find looked for is in its excerpts and hits
		rescope(doc)
		items, _ := doc["items"].([]any)
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				rescope(m)
			}
		}
		raw, err := canonical.Canonical(doc)
		if err != nil {
			return err
		}
		digest, err := redactedDigest(raw)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE context_packages SET document = $2, requested_by = $3, redacted = true, digest = $4 WHERE id = $1`, p.id, string(raw), marker, digest); err != nil {
			return err
		}
		*n++
	}
	return nil
}

// redactPackages rewrites the stored document of every package citing an erased item: the item's
// excerpt and title become the tombstone; the original digest stays as the record of what was
// sealed and redacted = true says the two no longer match.
func (s *Store) redactPackages(ctx context.Context, tx pgx.Tx, e *Erasure, n *int) error {
	targets := map[string]bool{}
	for _, id := range e.RecordIDs {
		targets[id] = true
	}
	for _, id := range e.DocumentIDs {
		targets[id] = true
	}
	all := append(append([]string{}, e.RecordIDs...), e.DocumentIDs...)
	uris := map[string]string{} // the uri a document has now (a personal one was rewritten by the content domain)
	if len(e.DocumentIDs) > 0 {
		ur, err := tx.Query(ctx, `SELECT id::text, uri FROM knowledge_documents WHERE id = ANY($1::uuid[])`, e.DocumentIDs)
		if err != nil {
			return err
		}
		for ur.Next() {
			var id, uri string
			if err := ur.Scan(&id, &uri); err != nil {
				ur.Close()
				return err
			}
			uris[id] = uri
		}
		ur.Close()
		if err := ur.Err(); err != nil {
			return err
		}
	}
	rows, err := tx.Query(ctx, `SELECT id::text, document, consulted && $2::uuid[] FROM context_packages
		WHERE item_refs @> ANY(SELECT jsonb_build_array(jsonb_build_object('id', x)) FROM unnest($1::text[]) AS x) OR consulted && $2::uuid[]`, all, orEmpty(e.DocumentIDs))
	if err != nil {
		return err
	}
	type pkg struct {
		id, doc   string
		consulted bool // a read or a find looked into an erased document (D76), whatever it returned
	}
	var pkgs []pkg
	for rows.Next() {
		var p pkg
		if err := rows.Scan(&p.id, &p.doc, &p.consulted); err != nil {
			rows.Close()
			return err
		}
		pkgs = append(pkgs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range pkgs {
		var doc map[string]any
		if err := json.Unmarshal([]byte(p.doc), &doc); err != nil {
			return err
		}
		items, _ := doc["items"].([]any)
		changed := p.consulted
		for _, it := range items {
			m, _ := it.(map[string]any)
			if id, _ := m["id"].(string); targets[id] {
				m["excerpt"] = Erased
				delete(m, "hits") // where a text sits in the erased chunk (find, D73)
				delete(m, "hitCount")
				if loc, ok := m["locator"].(map[string]any); ok { // the section, worksheet and table names are text of the document (D76)
					delete(loc, "headings")
					delete(loc, "sheet")
					delete(loc, "table")
					if len(loc) == 0 {
						delete(m, "locator")
					}
				}
				if ref, _ := m["ref"].(string); ref != "" && uris[id] != "" {
					if i := strings.LastIndex(ref, "#"); i >= 0 {
						m["ref"] = uris[id] + ref[i:]
					} else {
						m["ref"] = uris[id]
					}
				}
				if _, ok := m["title"]; ok {
					m["title"] = Erased
				}
				delete(m, "entities")
				changed = true
			}
		}
		if !changed {
			continue
		}
		// what a find looked for is text of the erased document, and what a read asked for names its sections (D75, D76): the
		// query of a package that consulted the document goes, with or without items
		if p.consulted {
			doc["query"] = Erased
		}
		eraseSought(doc) // D82: a redacted package holds no excerpt of any item
		raw, err := canonical.Canonical(doc)
		if err != nil {
			return err
		}
		digest, err := redactedDigest(raw)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE context_packages SET document = $2, redacted = true, digest = $3 WHERE id = $1`, p.id, string(raw), digest); err != nil {
			return err
		}
		*n++
	}
	return nil
}

// redactedDigest is the digest of a package after its text was redacted (D82). The sealed digest is the hash of the original document,
// so anyone who guesses the question can recompute it and see that the guess was right; once the query is gone that confirmation
// must be gone too, and the original digest with it. What stays is the digest of the redacted document, which says nothing about the
// original; `redacted` still tells the reader that the package is not what was sealed.
func redactedDigest(doc []byte) (string, error) { return canonical.Digest(json.RawMessage(doc)) }

// jsonEscaped is s as it appears inside a JSON string (without the quotes), for replacing it in the text form of a jsonb value.
func jsonEscaped(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimSpace(b.String())
	return out[1 : len(out)-1]
}

// claimSubjectMemories puts under the erasure the memories that reached the subject's scope after the request was approved.
func (s *Store) claimSubjectMemories(ctx context.Context, tx pgx.Tx, e *Erasure) error {
	rows, err := tx.Query(ctx, `SELECT id::text FROM memory_records WHERE scope_kind = 'subject' AND scope_id = $1 AND erasure_id IS NULL`, e.subject)
	if err != nil {
		return err
	}
	var late []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		late = append(late, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(late) == 0 {
		return nil
	}
	if err := setBarrier(ctx, tx, e.ID, e.marker(), late, nil); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE erasures SET record_ids = record_ids || $2::uuid[] WHERE id = $1`, e.ID, late); err != nil {
		return err
	}
	e.RecordIDs = append(e.RecordIDs, late...)
	return nil
}

// scrubSubjectNames takes the subject's name out of what stays after a subject erasure (D82): the scope of their records, who wrote,
// recorded or withdrew something, and the lists that name them. A list that names a subject among others keeps a place for them (the
// marker), so that an ACL which named only them does not become an ACL that names no one, which would let everyone read.
func (s *Store) scrubSubjectNames(ctx context.Context, tx pgx.Tx, e *Erasure, count func(q string, args ...any) error) error {
	m := e.marker()
	stmts := []string{
		`UPDATE memory_records SET scope_id = $2 WHERE scope_kind = 'subject' AND scope_id = $1`,
		`UPDATE memory_records SET created_by = $2 WHERE created_by = $1`,
		`UPDATE memory_records SET prov_recorded_by = $2 WHERE prov_recorded_by = $1`,
		`UPDATE memory_records SET revoked_by = $2 WHERE revoked_by = $1`,
		`UPDATE memory_records SET acl_subjects = array_replace(acl_subjects, $1, $2) WHERE $1 = ANY(acl_subjects)`,
		`UPDATE knowledge_documents SET acl_subjects = array_replace(acl_subjects, $1, $2) WHERE $1 = ANY(acl_subjects)`,
		`UPDATE knowledge_documents SET created_by = $2 WHERE created_by = $1`,
		`UPDATE knowledge_bases SET created_by = $2 WHERE created_by = $1`,
		`UPDATE knowledge_bases SET manager_subjects = array_remove(manager_subjects, $1) WHERE $1 = ANY(manager_subjects)`,
		`UPDATE units SET members = array_remove(members, $1) WHERE $1 = ANY(members)`,
		`UPDATE units SET updated_by = $2 WHERE updated_by = $1`,
		`UPDATE sources SET created_by = $2 WHERE created_by = $1`,
		`UPDATE connectors SET created_by = $2 WHERE created_by = $1`,
		`UPDATE consolidations SET created_by = $2 WHERE created_by = $1`,
		`UPDATE consolidations SET acl_subjects = array_replace(acl_subjects, $1, $2) WHERE $1 = ANY(acl_subjects)`,
		`UPDATE ingest_jobs SET acl_subjects = array_replace(acl_subjects, $1, $2) WHERE $1 = ANY(acl_subjects)`,
		`UPDATE evaluations SET created_by = $2 WHERE created_by = $1`,
		`UPDATE tenant_policies SET updated_by = $2 WHERE updated_by = $1`,
		`UPDATE knowledge_aliases SET created_by = $2 WHERE created_by = $1`,
		`UPDATE knowledge_conversions SET requested_by = $2 WHERE requested_by = $1`,
	}
	for _, q := range stmts {
		args := []any{e.subject, m}
		if !strings.Contains(q, "$2") {
			args = args[:1]
		}
		if err := count(q, args...); err != nil {
			return err
		}
	}
	// the kept records of the subject's own "my memory" deletes, where they asked and approved themselves (D82). An erasure that two
	// erasers handled keeps both names, also when one of them is the subject here: who asked and who approved is the processing record.
	return count(`UPDATE erasures SET requested_by = $2, approved_by = $2 WHERE requested_by = $1 AND approved_by = $1 AND id <> $3`, e.subject, m, e.ID)
}

// SubjectHMAC is the form a subject takes in the kept record of an erasure: HMAC-SHA256 under the tenant's key (D82).
func SubjectHMAC(key []byte, subject string) string { return hmacHex(key, "subject", subject) }

// verifySubjectGone reads every table of the catalog (ordinary and partitioned, not the partitions, which the parent covers) and fails when the
// subject is still named anywhere: a text column equal to it, a text array holding it, a JSON value (at any depth, decoded) equal to it. It is the
// one check of "verified", so a table nobody told this code about is checked all the same. A table the service role cannot read fails the
// verification, named: not reading it would be a claim that it holds nothing. Excluded, by name: the erasure records (the kept processing record
// still holds the subject until the very end), the tenants' keys, the schema's own list, and the audit rows of the erasures (supplement four).
func verifySubjectGone(ctx context.Context, tx pgx.Tx, subject string) error {
	excluded := map[string]string{"erasures": "", "tenant_keys": "", "schema_migrations": "", "tenants": "", "audit_events": " AND (action NOT LIKE 'erasure.%' OR detail ->> 'direct' = 'true')"}
	rows, err := tx.Query(ctx, `SELECT c.relname, a.attname, a.atttypid::regtype::text, has_table_privilege(c.oid, 'SELECT')
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY c.relname, a.attnum`)
	if err != nil {
		return err
	}
	type col struct{ table, name, typ string }
	var cols []col
	unreadable := map[string]bool{}
	for rows.Next() {
		var c col
		var readable bool
		if err := rows.Scan(&c.table, &c.name, &c.typ, &readable); err != nil {
			rows.Close()
			return err
		}
		if _, skip := excluded[c.table]; skip && c.table != "audit_events" {
			continue
		}
		if !readable {
			unreadable[c.table] = true
			continue
		}
		cols = append(cols, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(unreadable) > 0 {
		var names []string
		for t := range unreadable {
			names = append(names, t)
		}
		sort.Strings(names)
		return fmt.Errorf("table %s cannot be read by the service role, so the subject cannot be shown to be gone from it", strings.Join(names, ", "))
	}
	var leaks []string
	for _, c := range cols {
		var cond string
		switch c.typ {
		case "text", "character varying", "character", "name", "citext":
			cond = pgx.Identifier{c.name}.Sanitize() + ` = $1`
		case "text[]", "character varying[]", "character[]", "name[]":
			cond = `$1 = ANY(` + pgx.Identifier{c.name}.Sanitize() + `)`
		case "json", "jsonb":
			cond = `jsonb_path_exists(` + pgx.Identifier{c.name}.Sanitize() + `::jsonb, '$.** ? (@ == $s)', jsonb_build_object('s', $1::text))`
		default:
			continue
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{c.table}.Sanitize()+` WHERE `+cond+excluded[c.table], subject).Scan(&n); err != nil {
			return fmt.Errorf("%s.%s: %w", c.table, c.name, err)
		}
		if n > 0 {
			leaks = append(leaks, fmt.Sprintf("%s.%s (%d rows)", c.table, c.name, n))
		}
	}
	if len(leaks) > 0 {
		return fmt.Errorf("the subject is still named in %s", strings.Join(leaks, ", "))
	}
	return nil
}
