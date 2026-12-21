package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
)

// ItemRef names a record or document a package cited.
type ItemRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// StoredPackage is a package as read back: the sealed envelope plus what went stale since (D5, D6).
type StoredPackage struct {
	Envelope  cmi.Envelope `json:"envelope"`
	Stale     bool         `json:"stale"`
	StaleIDs  []string     `json:"staleItems"`
	ExpiredAt time.Time    `json:"expiresAt"`
	Redacted  bool         `json:"redacted"` // D20: erased items' plaintext was removed; the digest is of the sealed original
}

// SavePackage stores a sealed package.
func (s *Store) SavePackage(ctx context.Context, tenant string, env *cmi.Envelope, p *cmi.Package) error {
	return s.SaveConsultingPackage(ctx, tenant, env, p, nil)
}

// SaveConsultingPackage stores a sealed package and the versions of documents it consulted - what a read or a find looked
// into, whether or not any item came out of it (D76): erasing a document finds the packages that consulted it by these.
func (s *Store) SaveConsultingPackage(ctx context.Context, tenant string, env *cmi.Envelope, p *cmi.Package, consulted []string) error {
	if consulted == nil {
		consulted = []string{}
	}
	refs := make([]ItemRef, 0, len(p.Items))
	for _, it := range p.Items {
		refs = append(refs, ItemRef{Kind: it.Kind, ID: it.ID})
	}
	raw, _ := json.Marshal(refs)
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO context_packages (id, tenant_id, requested_by, digest, document, item_refs, expires_at, consulted) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::uuid[])`,
			p.ID, tenant, p.RequestedBy, env.Digest, string(env.Document), raw, p.ExpiresAt, consulted)
		return err
	})
}

// GetPackage reads a package back for the principal that requested it (or an administrator) and
// reports which cited items have since expired, been revoked or superseded. A knowledge document is current
// by the one definition of D52: no newer version of its base and uri is in force, it is not revoked, expired or
// erased, and its base is active.
func (s *Store) GetPackage(ctx context.Context, tenant, id, requester, caller string) (*StoredPackage, error) {
	var out StoredPackage
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var doc, by string
		var refs []byte
		if err := tx.QueryRow(ctx, `SELECT digest, document, item_refs, expires_at, redacted, requested_by FROM context_packages WHERE id = $1 AND ($2 = '' OR requested_by = $2)`, id, requester).
			Scan(&out.Envelope.Digest, &doc, &refs, &out.ExpiredAt, &out.Redacted, &by); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fail("NOT_FOUND", "package not found")
			}
			return err
		}
		if err := auditPackageRead(ctx, tx, tenant, caller, by, id, "get"); err != nil {
			return err
		}
		out.Envelope.Document = json.RawMessage(doc)
		var items []ItemRef
		if err := json.Unmarshal(refs, &items); err != nil {
			return err
		}
		out.StaleIDs = []string{}
		for _, it := range items {
			var ok bool
			var err error
			switch it.Kind {
			case cmi.ItemMemory:
				err = tx.QueryRow(ctx, `SELECT status = 'active' AND (valid_until IS NULL OR valid_until > now()) FROM memory_records WHERE id = $1`, it.ID).Scan(&ok)
			default:
				err = tx.QueryRow(ctx, `SELECT true`+knowledgeCurrentSQL+` FROM knowledge_documents d WHERE d.id = $1`, it.ID).Scan(&ok)
			}
			if errors.Is(err, pgx.ErrNoRows) {
				ok = false
			} else if err != nil {
				return err
			}
			if !ok {
				out.Stale = true
				out.StaleIDs = append(out.StaleIDs, it.ID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// VerifyPackage reports the current state of every item a package cites (D24). The requester (or
// an administrator, requester "") may ask; the package's validity is not extended.
func (s *Store) VerifyPackage(ctx context.Context, tenant, id, requester, caller string) (*cmi.Verification, error) {
	out := &cmi.Verification{PackageID: id, StaleItems: []string{}, Items: []cmi.ItemStatus{}, VerifiedAt: s.now().UTC().Truncate(time.Second)}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var refs []byte
		var by string
		if err := tx.QueryRow(ctx, `SELECT item_refs, expires_at, redacted, requested_by FROM context_packages WHERE id = $1 AND ($2 = '' OR requested_by = $2)`, id, requester).Scan(&refs, &out.ExpiresAt, &out.Redacted, &by); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fail("NOT_FOUND", "package not found")
			}
			return err
		}
		if err := auditPackageRead(ctx, tx, tenant, caller, by, id, "verify"); err != nil {
			return err
		}
		var items []ItemRef
		if err := json.Unmarshal(refs, &items); err != nil {
			return err
		}
		for _, it := range items {
			st := cmi.ItemStatus{Kind: it.Kind, ID: it.ID, Status: "missing"}
			var err error
			if it.Kind == cmi.ItemMemory {
				err = tx.QueryRow(ctx, `SELECT status, version, status = 'active' AND (valid_until IS NULL OR valid_until > now()) AND erasure_id IS NULL FROM memory_records WHERE id = $1`, it.ID).Scan(&st.Status, &st.Version, &st.Usable)
			} else {
				err = tx.QueryRow(ctx, `SELECT `+docStatusSQL+`, d.revision, true`+knowledgeCurrentSQL+` FROM knowledge_documents d WHERE d.id = $1`, it.ID).Scan(&st.Status, &st.Version, &st.Usable)
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if !st.Usable {
				out.Stale = true
				out.StaleItems = append(out.StaleItems, it.ID)
			}
			out.Items = append(out.Items, st)
		}
		out.ExpiresAt = out.ExpiresAt.UTC()
		return nil
	})
	return out, err
}

// Sweep marks records and documents past their validity as expired (D6). It runs across tenants
// under the sweeper policy and returns how many rows changed.
func (s *Store) Sweep(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'sweeper', true)`); err != nil {
			return err
		}
		a, err := tx.Exec(ctx, `UPDATE memory_records SET status = 'expired', version = version + 1 WHERE status = 'active' AND valid_until IS NOT NULL AND valid_until <= now()`)
		if err != nil {
			return err
		}
		b, err := tx.Exec(ctx, `UPDATE knowledge_documents SET status = 'expired', revision = revision + 1 WHERE status = 'active' AND valid_until IS NOT NULL AND valid_until <= now()`)
		if err != nil {
			return err
		}
		// idempotency keys outlive their use by a day (D19)
		if _, err := tx.Exec(ctx, `DELETE FROM idempotency_keys WHERE created_at < now() - interval '24 hours'`); err != nil {
			return err
		}
		n = int(a.RowsAffected() + b.RowsAffected())
		return nil
	})
	return n, err
}

// ReapBatch is the most versions one tick withdraws.
const ReapBatch = 500

// ReaperActor is who the audit and revoked_by name for a withdrawal the sweeper makes: the service itself, in the form of the
// erasure worker's actor ("idp-cmi/erasure").
const ReaperActor = "idp-cmi/sweeper"

// pendingExpiredSQL is the predicate of the rule (ADR-0001 D95) over knowledge_documents d, with $1 the ttl as an interval: the
// version is pending, not under erasure, and nothing has happened to it since now() - ttl. What happened is the later of its creation
// and its jobs' creation (the original was stored: that is when a job is queued) and end; a running job whose lease has not lapsed
// is happening now, whatever the times say. The database's clock only.
const pendingExpiredSQL = `d.status = 'pending' AND d.erasure_id IS NULL AND d.created_at < now() - $1::interval
	AND NOT EXISTS (SELECT 1 FROM knowledge_conversions j WHERE j.document_id = d.id AND (
		j.created_at >= now() - $1::interval
		OR j.finished_at >= now() - $1::interval
		OR (j.state = 'running' AND j.lease_until > now())))`

// ReapPending withdraws the versions that wait for their original and have seen no activity for ttl (ADR-0001 D95), at most
// ReapBatch (or s.ReapBatchSize) a call, and returns how many. ttl <= 0 does nothing. It is the sweeper's, under its role, in one
// transaction and with no call to anything outside the database:
//   - the candidates are locked FOR UPDATE SKIP LOCKED: a version that a commit, an upload of its original or a retry holds is not
//     waited for, it is left for the next tick; all of them take the version's row lock before they change anything;
//   - the rule is judged again, in a new statement, over the rows now held, so that what was committed between the first look and
//     the lock is seen;
//   - each is withdrawn by the same core as a member's withdrawal (withdrawVersion), which names status = 'pending' itself.
func (s *Store) ReapPending(ctx context.Context, ttl time.Duration) (int, error) {
	if ttl <= 0 {
		return 0, nil
	}
	limit := ReapBatch
	if s.ReapBatchSize > 0 {
		limit = s.ReapBatchSize
	}
	iv := fmt.Sprintf("%d milliseconds", ttl.Milliseconds())
	n := 0
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		n = 0
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'sweeper', true)`); err != nil {
			return err
		}
		locked, err := tx.Query(ctx, `SELECT d.id::text FROM knowledge_documents d WHERE `+pendingExpiredSQL+` ORDER BY d.created_at, d.id LIMIT $2 FOR UPDATE OF d SKIP LOCKED`, iv, limit)
		if err != nil {
			return err
		}
		var ids []string
		for locked.Next() {
			var id string
			if err := locked.Scan(&id); err != nil {
				locked.Close()
				return err
			}
			ids = append(ids, id)
		}
		locked.Close()
		if err := locked.Err(); err != nil || len(ids) == 0 {
			return err
		}
		held, err := tx.Query(ctx, `SELECT d.id::text, d.tenant_id::text FROM knowledge_documents d WHERE d.id = ANY($2::uuid[]) AND `+pendingExpiredSQL+` ORDER BY d.created_at, d.id`, iv, ids)
		if err != nil {
			return err
		}
		type victim struct{ id, tenant string }
		var victims []victim
		for held.Next() {
			var v victim
			if err := held.Scan(&v.id, &v.tenant); err != nil {
				held.Close()
				return err
			}
			victims = append(victims, v)
		}
		held.Close()
		if err := held.Err(); err != nil {
			return err
		}
		for _, v := range victims {
			// the tenant of the row, for the audit and the alias delete, which the tenant's policy guards
			if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, v.tenant); err != nil {
				return err
			}
			if ok, err := withdrawVersion(ctx, tx, v.id, ReaperActor, "pending_expired", 0, []string{"pending"}); err != nil {
				return err
			} else if !ok {
				continue
			}
			if err := Audit(ctx, tx, v.tenant, ReaperActor, "knowledge.revoke", v.id, map[string]any{"reason": "pending_expired"}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// auditPackageRead records that an administrator read or verified a package somebody else requested (ADR-0001 D78): the one
// exception to "a package is read by its requester", kept for verification and audit, and not silent. caller is empty for the
// service's own reads (the evaluation), which are not audited.
func auditPackageRead(ctx context.Context, tx pgx.Tx, tenant, caller, requestedBy, id, via string) error {
	if caller == "" || caller == requestedBy {
		return nil
	}
	return Audit(ctx, tx, tenant, caller, "package.read_other", id, map[string]any{"via": via, "requestedBy": requestedBy})
}
