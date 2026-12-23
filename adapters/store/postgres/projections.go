package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
)

// enqueueProjection records, inside the writer's transaction, that a row needs its vector projected
// (D26). kind is memory or chunk; version is the row's version / revision at this moment.
func enqueueProjection(ctx context.Context, tx pgx.Tx, tenant, kind, objectID string, seq, version int, action string) error {
	_, err := tx.Exec(ctx, `INSERT INTO projection_events (tenant_id, kind, object_id, seq, version, action) VALUES ($1, $2, $3, $4, $5, $6)`, tenant, kind, objectID, seq, version, action)
	return err
}

// ProjectionStatus is a tenant's projection backlog.
type ProjectionStatus struct {
	Pending          int            `json:"pending"`
	OldestAgeSeconds float64        `json:"oldestAgeSeconds"`
	ByKind           map[string]int `json:"byKind"`
	Model            string         `json:"model,omitempty"`
	CheckedAt        time.Time      `json:"checkedAt"`
}

// ProjectionBacklog reports a tenant's unprocessed projection events.
func (s *Store) ProjectionBacklog(ctx context.Context, tenant string) (*ProjectionStatus, error) {
	out := &ProjectionStatus{ByKind: map[string]int{}, CheckedAt: s.now().UTC()}
	if s.Embedder != nil {
		out.Model = s.Embedder.Model()
	}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT kind, count(*), coalesce(extract(epoch FROM now() - min(created_at)), 0) FROM projection_events WHERE processed_at IS NULL GROUP BY kind`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind string
			var n int
			var age float64
			if err := rows.Scan(&kind, &n, &age); err != nil {
				return err
			}
			out.ByKind[kind] = n
			out.Pending += n
			if age > out.OldestAgeSeconds {
				out.OldestAgeSeconds = age
			}
		}
		return rows.Err()
	})
	return out, err
}

// ProjectionLag is the age in seconds of a tenant's oldest unprocessed event (0 when none): what a
// package reports so a consumer knows the vector index may be behind the canonical rows.
func (s *Store) ProjectionLag(ctx context.Context, tenant string) (float64, error) {
	var lag float64
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(extract(epoch FROM now() - min(created_at)), 0) FROM projection_events WHERE processed_at IS NULL`).Scan(&lag)
	})
	return lag, err
}

// DefaultClaimLease is how long a projection pass owns the events it claimed when the store's ClaimLease is not set.
const DefaultClaimLease = 10 * time.Minute

type projEvent struct {
	id             int64
	kind, objectID string
	seq, version   int
	action         string
	text           string
}

// Project works up to limit pending events across tenants (D26, D80) in three steps, none of which holds a database transaction
// across the embedder: (1) in a short transaction it claims the events (a lease and a token), finishes at once those that need no
// embedding (the row is gone, erased, no longer active, a newer version, above the tenant's ceiling, or has its vector of the current
// model already, D102; or the event is a delete), and reads the text of the rest; (2) it embeds, outside any transaction; (3) in a
// second short transaction it writes each vector only where the row still is what was embedded (same version or revision, same text,
// not erased, still active, within the ceiling of now) and marks the event processed only if the claim is still its own and the event
// was not retired meanwhile. Without an embedder nothing is processed and the backlog stays visible. A claim whose lease has run out
// (a worker that died) is taken again by a later pass.
func (s *Store) Project(ctx context.Context, limit int) (int, error) {
	if s.Embedder == nil || s.held() {
		return 0, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	model := s.Embedder.Model()
	lease := s.ClaimLease
	if lease <= 0 {
		lease = DefaultClaimLease
	}
	token := NewUUID()
	done := 0
	var toEmbed []*projEvent
	// step 1: claim
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'embedder', true)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, kind, object_id::text, seq, version, action FROM projection_events
			WHERE processed_at IS NULL AND (claimed_until IS NULL OR claimed_until < now()) ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		var events []*projEvent
		for rows.Next() {
			e := &projEvent{}
			if err := rows.Scan(&e.id, &e.kind, &e.objectID, &e.seq, &e.version, &e.action); err != nil {
				rows.Close()
				return err
			}
			events = append(events, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		b := &pgx.Batch{}
		var claimed []int64
		for _, e := range events {
			if e.action == "upsert" {
				var text string
				var current int
				var active bool
				var err error
				// D29: content above the tenant's external-model ceiling is never embedded; the event is done. So is that of a row which has its
				// vector already, from the write (D102), in the words of the backfill: the two loops agree on what needs one
				ceiling := sensitivityRankSQL("coalesce(tp.external_model_ceiling, 'internal')")
				if e.kind == "memory" {
					err = tx.QueryRow(ctx, `SELECT m.content, m.version, m.status = 'active' AND m.erasure_id IS NULL AND (m.embed_error IS NULL OR m.embed_error_model IS DISTINCT FROM $2) AND (m.embedding IS NULL OR m.embedding_model IS DISTINCT FROM $2) AND `+sensitivityRankSQL("m.sensitivity")+` <= `+ceiling+`
						FROM memory_records m LEFT JOIN tenant_policies tp ON tp.tenant_id = m.tenant_id WHERE m.id = $1`, e.objectID, model).Scan(&text, &current, &active)
				} else {
					err = tx.QueryRow(ctx, `SELECT c.index_text, d.revision, d.status IN ('active', 'superseded') AND (c.embed_error IS NULL OR c.embed_error_model IS DISTINCT FROM $3) AND (c.embedding IS NULL OR c.embedding_model IS DISTINCT FROM $3) AND d.erasure_id IS NULL AND `+sensitivityRankSQL("d.sensitivity")+` <= `+ceiling+`
						FROM knowledge_chunks c JOIN knowledge_documents d ON d.id = c.document_id LEFT JOIN tenant_policies tp ON tp.tenant_id = d.tenant_id WHERE c.document_id = $1 AND c.seq = $2`, e.objectID, e.seq, model).Scan(&text, &current, &active)
				}
				if err == nil && active && current == e.version {
					e.text = text
					toEmbed = append(toEmbed, e)
					claimed = append(claimed, e.id)
					continue
				}
				// gone, superseded by a newer version, no longer active, or it has its vector: nothing to project, the event is done
			}
			if e.action == "delete" {
				if e.kind == "memory" {
					b.Queue(`UPDATE memory_records SET embedding = NULL WHERE id = $1 AND status <> 'active'`, e.objectID)
				} else {
					b.Queue(`UPDATE knowledge_chunks c SET embedding = NULL FROM knowledge_documents d WHERE c.document_id = $1 AND d.id = c.document_id AND d.status NOT IN ('active', 'superseded')`, e.objectID)
				}
			}
			b.Queue(`UPDATE projection_events SET processed_at = now(), attempts = attempts + 1 WHERE id = $1`, e.id)
			done++
		}
		if len(claimed) > 0 {
			b.Queue(`UPDATE projection_events SET claimed_until = now() + $2::interval, claim_token = $3 WHERE id = ANY($1::bigint[])`, claimed, fmt.Sprintf("%d seconds", int(lease.Seconds())), token)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil || len(toEmbed) == 0 {
		return done, err
	}
	release := func(which func(i int) bool) { // the claim goes back (of the events which selects), the attempt is counted so a dead endpoint is visible
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		ids := make([]int64, 0, len(toEmbed))
		for i, e := range toEmbed {
			if which(i) {
				ids = append(ids, e.id)
			}
		}
		_ = pgx.BeginFunc(rctx, s.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(rctx, `SELECT set_config('app.role', 'embedder', true)`); err != nil {
				return err
			}
			_, err := tx.Exec(rctx, `UPDATE projection_events SET attempts = attempts + 1, claimed_until = NULL, claim_token = NULL WHERE id = ANY($1::bigint[]) AND claim_token = $2 AND processed_at IS NULL`, ids, token)
			return err
		})
	}
	// step 2: embed, with no transaction and no connection held. Memory texts and chunks go through one embedEach, so one text the
	// embedder cannot take does not keep every other event pending: it is recorded on its own row (D83) and its event is done.
	texts := make([]string, len(toEmbed))
	for i, e := range toEmbed {
		if e.kind == "memory" {
			texts[i] = s.memoryIndexText(e.text) // the rune budget, then the bound on index texts (D49, D83)
		} else {
			texts[i] = cutUTF8(e.text, cmi.MaxIndexTextBytes)
		}
	}
	originals := make([]string, len(toEmbed)) // the memory texts before the cut, for the half-budget retry (D90); "" for a chunk
	for i, e := range toEmbed {
		if e.kind == "memory" {
			originals[i] = e.text
		}
	}
	vecs, fails, embedErr := s.embedEach(ctx, texts, originals)
	// step 3: write, under the guards
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'embedder', true)`); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for i, e := range toEmbed {
			if !settled(vecs, fails, i) { // an endpoint fault ended the pass before this one (D91): its event goes back with the claim
				continue
			}
			if e.kind == "memory" {
				s.queueMemoryEmbedding(b, e.objectID, e.version, vecs[i], fails[i], model)
			} else if vecs[i] == nil { // a chunk the embedder did not take: recorded, its event is done, the backfill retries a transient one
				s.queueChunkEmbedding(b, e.objectID, e.seq, nil, fails[i], model, e.text)
			} else {
				b.Queue(`UPDATE knowledge_chunks c SET embedding = $3, embedding_model = $4, embed_error = NULL, embed_error_model = NULL, embed_attempts = 0, embed_retry_at = NULL
					FROM knowledge_documents d WHERE c.document_id = $1 AND c.seq = $2 AND d.id = c.document_id AND d.revision = $5 AND c.index_text = $6
					AND d.erasure_id IS NULL AND d.status IN ('active', 'superseded')`+documentCeilingGuard, e.objectID, e.seq, vecs[i], model, e.version, e.text)
			}
			// an event an erasure retired meanwhile keeps its reason; one another worker re-claimed after the lease ran out is theirs
			b.Queue(`UPDATE projection_events SET processed_at = now(), attempts = attempts + 1 WHERE id = $1 AND processed_at IS NULL AND claim_token = $2`, e.id, token)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		release(func(int) bool { return true })
		return done, err
	}
	n := 0
	for i := range toEmbed {
		if settled(vecs, fails, i) {
			n++
		}
	}
	if embedErr != nil {
		release(func(i int) bool { return !settled(vecs, fails, i) })
		return done + n, embedErr
	}
	return done + n, nil
}
