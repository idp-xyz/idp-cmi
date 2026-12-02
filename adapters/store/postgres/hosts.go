package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/canonical"
)

// MaxHostRedactions caps each list of the HOST-only route (ADR-0001 D82).
const MaxHostRedactions = 1000

// RunRefRE is a provenance reference of a conversation memory: run:<id>.
var RunRefRE = regexp.MustCompile(`^run:[A-Za-z0-9_.:-]{1,128}$`)

// HostRedaction is the answer to POST /internal/v1/hosts/redactions: one entry per id asked for.
type HostRedaction struct {
	Tenant   string             `json:"tenant"` // the tenant of the caller's token, so that HOST can see a credential and a tenant that do not belong together
	Packages []PackageRedaction `json:"packages"`
	RunRefs  []RunRefErasure    `json:"runRefs"`
}

// PackageRedaction: status is redacted (done now or before) or not_found (no such package in the tenant).
type PackageRedaction struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// RunRefErasure: status is erased (records memories were erased now) or none (nothing carries the reference, or it was erased before).
type RunRefErasure struct {
	Ref       string `json:"ref"`
	Status    string `json:"status"`
	Records   int    `json:"records"`
	ErasureID string `json:"erasureId,omitempty"`
}

// ValidateHostRedactions checks the lists of a request.
func ValidateHostRedactions(packageIDs, runRefs []string) error {
	if len(packageIDs)+len(runRefs) == 0 {
		return errors.New("give packageIds or runRefs")
	}
	if len(packageIDs) > MaxHostRedactions || len(runRefs) > MaxHostRedactions {
		return errors.New("at most 1000 packageIds and 1000 runRefs")
	}
	for _, id := range packageIDs {
		if !IsUUID(id) {
			return errors.New("packageIds must be UUIDs")
		}
	}
	for _, r := range runRefs {
		if !RunRefRE.MatchString(r) {
			return errors.New("runRefs must be run:<id> (letters, digits, _ . : -, at most 128)")
		}
	}
	return nil
}

// HostRedactions is what HOST asks when a session is deleted (ADR-0001 D82, H6 section 6.1): the packages the session's runs
// resolved lose their question and purpose and their digest (the unsalted digest would let anyone confirm a guessed question), and
// the memories the runs wrote (provenance ref run:<id>, and the facts under it, run:<id>/...: an exact prefix, so run:12 is not run:123) are erased for real, text and vectors. The packages are those of the member
// or of HOST itself, found by the ids HOST collected from its run events; the ids are unguessable and the tenant is the caller's.
// Idempotent: a repeat answers the same, and erases nothing twice.
func (s *Store) HostRedactions(ctx context.Context, tenant, host, subject string, packageIDs, runRefs []string) (*HostRedaction, error) {
	if err := ValidateHostRedactions(packageIDs, runRefs); err != nil {
		return nil, fail("INVALID", "%s", err)
	}
	out := &HostRedaction{Tenant: tenant, Packages: []PackageRedaction{}, RunRefs: []RunRefErasure{}}
	marker := "deleted-" + NewUUID()[:8] // one per request, random: it cannot be traced back to the member (D82)
	for _, id := range unique(packageIDs) {
		ok, err := s.redactPackageText(ctx, tenant, id, marker, host, subject)
		if err != nil {
			return nil, err
		}
		st := "not_found"
		if ok {
			st = "redacted"
		}
		out.Packages = append(out.Packages, PackageRedaction{ID: id, Status: st})
	}
	byRef := map[string][]string{}
	for _, ref := range unique(runRefs) {
		var ids []string
		if err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id::text FROM memory_records WHERE (prov_ref = $1 OR (left(prov_ref, length($1) + 1) = $1 || '/')) AND erasure_id IS NULL`, ref)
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
		}); err != nil {
			return nil, err
		}
		byRef[ref] = ids
	}
	erasureOf := map[string]string{}
	var all []string
	for _, ref := range unique(runRefs) {
		all = append(all, byRef[ref]...)
	}
	for start := 0; start < len(all); start += MaxHostRedactions {
		end := min(start+MaxHostRedactions, len(all))
		er, err := s.EraseNow(ctx, tenant, ErasureSelector{RecordIDs: all[start:end], Reason: "host: the memories of deleted sessions"}, host)
		if err != nil {
			return nil, err
		}
		if er == nil {
			continue
		}
		for _, id := range er.RecordIDs {
			erasureOf[id] = er.ID
		}
		_ = s.PurgeErasure(ctx, tenant, er.ID) // a failed purge is the Worker's to retry; the barrier already hides the records
	}
	for _, ref := range unique(runRefs) {
		r := RunRefErasure{Ref: ref, Status: "none"}
		for _, id := range byRef[ref] {
			if eid, ok := erasureOf[id]; ok {
				r.Records++
				r.ErasureID = eid
			}
		}
		if r.Records > 0 {
			r.Status = "erased"
		}
		out.RunRefs = append(out.RunRefs, r)
	}
	return out, nil
}

// redactPackageText clears the question and the purpose of one package and replaces its digest, in one transaction; false when
// there is no such package. The same treatment as the packages of an erased subject (D57), here without erasing anything else.
func (s *Store) redactPackageText(ctx context.Context, tenant, id, marker, host, subject string) (bool, error) {
	found := false
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var docRaw, by string
		if err := tx.QueryRow(ctx, `SELECT document, requested_by FROM context_packages WHERE id = $1 FOR UPDATE`, id).Scan(&docRaw, &by); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		found = true
		var doc map[string]any
		if err := json.Unmarshal([]byte(docRaw), &doc); err != nil {
			return err
		}
		doc["query"] = Erased
		if _, ok := doc["purpose"]; ok {
			doc["purpose"] = Erased
		}
		eraseSought(doc)
		// the package is tied to no one any more (D82). Without a subject HOST says nothing about whose it is: the requester is whoever asked,
		// and goes. With one, the package is the subject's or HOST's own (HOST asked, with the subject's scope): then the requester and every
		// scope that names the subject or the requester become the marker; a package another member asked for keeps its requester.
		marked := strings.HasPrefix(by, "deleted-") || strings.HasPrefix(by, "erased-")
		tie := !marked && (subject == "" || by == subject || by == host)
		names := []string{subject, by}
		if !tie {
			names = []string{subject}
		}
		if tie {
			doc["requestedBy"] = marker
		}
		rescopeTo(doc, names, marker)
		raw, err := canonical.Canonical(doc)
		if err != nil {
			return err
		}
		if string(raw) == docRaw && !tie {
			return nil // already done: the same answer, nothing to write
		}
		newBy := by
		if tie {
			newBy = marker
		}
		digest, err := redactedDigest(raw)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE context_packages SET document = $2, redacted = true, digest = $3, requested_by = $4 WHERE id = $1`, id, string(raw), digest, newBy)
		return err
	})
	return found, err
}

// hasSought says an item of the package still carries an excerpt.
func hasSought(doc map[string]any) bool {
	items, _ := doc["items"].([]any)
	for _, it := range items {
		if m, ok := it.(map[string]any); ok && (m["excerpt"] != nil && m["excerpt"] != Erased || m["hits"] != nil || m["hitCount"] != nil) {
			return true
		}
	}
	return false
}

// eraseSought leaves a redacted package an index of the item ids that came back, not text (D82): every item loses its excerpt, and the
// hits and their count. For a find the excerpt and hits are the sought text (excerpt[offset:offset+length]); for a read or a resolve they
// are the passages the member looked at, and the member is still there after a deleted conversation or an erased colleague, still linked
// to the package by requested_by: which passages of which documents they read is data about them. The ids, refs and counts stay.
func eraseSought(doc map[string]any) {
	items, _ := doc["items"].([]any)
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if _, has := m["excerpt"]; has {
			m["excerpt"] = Erased
		}
		delete(m, "hits")
		delete(m, "hitCount")
	}
}

// rescopeTo replaces the id of a subject scope that names who with the marker: in the package's own scope and in its items'.
func rescopeTo(doc map[string]any, who []string, marker string) {
	re := func(m map[string]any) {
		if sc, ok := m["scope"].(map[string]any); ok {
			for _, w := range who {
				if w != "" && sc["id"] == w {
					sc["id"] = marker
				}
			}
		}
	}
	re(doc)
	items, _ := doc["items"].([]any)
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			re(m)
		}
	}
}
