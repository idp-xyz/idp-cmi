package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
	"idp-cmi/internal/embedding"
)

// memoryIndexText is the text of a memory record that goes to the embedder: cut at a rune boundary to the token budget (an estimate,
// D86, D90), then to MaxIndexTextBytes. Chunks are sized by the chunker and are only held to the byte bound.
func (s *Store) memoryIndexText(text string) string { return s.memoryIndexTextAt(text, 1) }

// memoryIndexTextAt is memoryIndexText at 1/divisor of the budget and of the byte bound.
func (s *Store) memoryIndexTextAt(text string, divisor int) string {
	n := s.MaxMemoryTokens
	if n <= 0 {
		n = cmi.DefaultMaxMemoryTokens
	}
	return cutUTF8(cmi.CutToTokens(text, n/divisor), cmi.MaxIndexTextBytes/divisor)
}

// shortReason bounds a recorded failure reason.
func shortReason(s string) string {
	if s == "" {
		s = "the embedder refused the text"
	}
	return cutUTF8(s, 300)
}

func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}

// DefaultProjectionGrace is how long a waiting projection event keeps its row from the backfill (D93): the projection ticks beside the backfill and
// embeds a new row itself, so the backfill leaves it alone; an event that has waited longer than this is stuck (an endpoint down for an hour, a dead
// worker) and its row is the backfill's again.
const DefaultProjectionGrace = 10 * time.Minute

func (s *Store) projectionGraceSeconds() float64 {
	if s.ProjectionGrace < 0 {
		return -1
	}
	if s.ProjectionGrace == 0 {
		return DefaultProjectionGrace.Seconds()
	}
	return s.ProjectionGrace.Seconds()
}

// BackfillEmbeddings vectorizes up to limit records and chunks that have no vector of the current
// model (D11): rows written while the endpoint was down or before it was configured, and rows
// embedded by a previous model. Runs across tenants under the embedder policy; returns rows updated.
func (s *Store) BackfillEmbeddings(ctx context.Context, limit int) (int, error) {
	if s.Embedder == nil || s.held() {
		return 0, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	model := s.Embedder.Model()
	grace := s.projectionGraceSeconds()
	type row struct {
		id      string
		seq     int
		text    string
		version int // memory rows: the version the text was read at
	}
	var mem, chunks []row
	// step 1: read, in a short transaction (D80)
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'embedder', true)`); err != nil {
			return err
		}
		ceiling := sensitivityRankSQL("coalesce(tp.external_model_ceiling, 'internal')")
		rows, err := tx.Query(ctx, `SELECT m.id::text, m.content, m.version FROM memory_records m LEFT JOIN tenant_policies tp ON tp.tenant_id = m.tenant_id
			WHERE m.status = 'active' AND m.erasure_id IS NULL AND (m.embed_error IS NULL OR m.embed_error_model IS DISTINCT FROM $1) AND (m.embed_retry_at IS NULL OR m.embed_retry_at <= now()) AND (m.embedding IS NULL OR m.embedding_model IS DISTINCT FROM $1) AND NOT ($3::float8 >= 0 AND EXISTS (SELECT 1 FROM projection_events pe WHERE pe.kind = 'memory' AND pe.object_id = m.id AND pe.processed_at IS NULL AND pe.created_at > now() - $3::float8 * interval '1 second')) AND `+sensitivityRankSQL("m.sensitivity")+` <= `+ceiling+` ORDER BY m.created_at LIMIT $2`, model, limit, grace)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.text, &r.version); err != nil {
				rows.Close()
				return err
			}
			mem = append(mem, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT c.document_id::text, c.seq, c.index_text FROM knowledge_chunks c JOIN knowledge_documents d ON d.id = c.document_id LEFT JOIN tenant_policies tp ON tp.tenant_id = d.tenant_id
			WHERE d.status IN ('active', 'superseded') AND d.erasure_id IS NULL AND (c.embed_error IS NULL OR c.embed_error_model IS DISTINCT FROM $1) AND (c.embed_retry_at IS NULL OR c.embed_retry_at <= now()) AND (c.embedding IS NULL OR c.embedding_model IS DISTINCT FROM $1) AND NOT ($3::float8 >= 0 AND EXISTS (SELECT 1 FROM projection_events pe WHERE pe.kind = 'chunk' AND pe.object_id = c.document_id AND pe.seq = c.seq AND pe.processed_at IS NULL AND pe.created_at > now() - $3::float8 * interval '1 second')) AND `+sensitivityRankSQL("d.sensitivity")+` <= `+ceiling+` ORDER BY d.created_at, c.seq LIMIT $2`, model, limit-len(mem), grace)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.seq, &r.text); err != nil {
				rows.Close()
				return err
			}
			chunks = append(chunks, r)
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil || len(mem)+len(chunks) == 0 {
		return 0, err
	}
	// step 2: embed, with no transaction and no connection held
	// memory texts and chunks go through one embedEach: a text the embedder cannot take is skipped with its reason and the others go on
	texts := make([]string, 0, len(mem)+len(chunks))
	for _, r := range mem {
		texts = append(texts, s.memoryIndexText(r.text)) // the rune budget, then the bound on index texts (D49, D83)
	}
	for _, r := range chunks {
		texts = append(texts, cutUTF8(r.text, cmi.MaxIndexTextBytes)) // rows written before the bound existed
	}
	originals := make([]string, len(texts)) // the memory texts before the cut, for the half-budget retry (D90); "" for a chunk
	for i, r := range mem {
		originals[i] = r.text
	}
	vecs, fails, embedErr := s.embedEach(ctx, texts, originals)
	// step 3: write, in a short transaction, each row only if it still is what was embedded
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'embedder', true)`); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for i, r := range mem {
			if !settled(vecs, fails, i) { // an endpoint fault ended the pass before this one (D91): nothing is recorded for it
				continue
			}
			// guarded by the version read and by the erasure barrier: the projection runs beside this loop (D79) and a row that moved on
			// while the embedder worked is the projection's, not a stale vector's
			s.queueMemoryEmbedding(b, r.id, r.version, vecs[i], fails[i], model)
		}
		for i, r := range chunks {
			if !settled(vecs, fails, len(mem)+i) {
				continue
			}
			s.queueChunkEmbedding(b, r.id, r.seq, vecs[len(mem)+i], fails[len(mem)+i], model, r.text)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range texts {
		if settled(vecs, fails, i) {
			n++
		}
	}
	return n, embedErr
}

// DefaultWriteEmbedTimeout is how long a memory write waits for its vector. idp-host gives a write 5 seconds: with 3 here it has its answer before it
// gives up when the endpoint hangs (at 5 it would always give up first and get the answer as a replay, one attempt more for every write). And a caller
// who gives up without an Idempotency-Key and tries again writes a second record: a longer wait would make that likelier.
const DefaultWriteEmbedTimeout = 3 * time.Second

// maxWriteEmbeds is how many memory writes may be at the embedder at once. A write that finds no place is not made to wait: the projection
// embeds it.
const maxWriteEmbeds = 8

// embedWritten gives records that were just committed their vectors (D101), in one call of the embedder, with no transaction and no connection held
// while it works. It tells its caller nothing, because it changes nothing for them: whatever goes wrong here - the endpoint fails or is slow,
// the caller left, the database does not answer - the records are stored, and the projection event of each of them is there. A failure is
// not recorded on the row either: that would keep the backfill from it.
func (s *Store) embedWritten(ctx context.Context, tenant string, records []writtenRecord) {
	if len(records) == 0 || s.Embedder == nil || ctx.Err() != nil {
		return
	}
	defer s.writeEmbeds.Add(-1)
	if s.writeEmbeds.Add(1) > maxWriteEmbeds {
		if s.Log != nil {
			s.Log.Debug("too many writes are being embedded; left for the projection", "records", len(records))
		}
		return
	}
	timeout := s.WriteEmbedTimeout
	if timeout <= 0 {
		timeout = DefaultWriteEmbedTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	texts := make([]string, len(records))
	for i, r := range records {
		texts[i] = r.text
	}
	vecs, model := s.embed(ctx, texts)
	if vecs == nil { // embed has logged why
		return
	}
	// as the tenant and not as the embedder, which may give a vector to an active record only (migration 0026): a candidate gets its own here
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if _, err := pinCeiling(ctx, tx, tenant); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for i, r := range records {
			b.Queue(`UPDATE memory_records`+memoryVectorSet+` WHERE id = $1 AND version = $2 AND erasure_id IS NULL AND status = $5 AND embedding IS NULL`+memoryCeilingGuard,
				r.id, r.version, vecs[i], model, r.status)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil && s.Log != nil {
		s.Log.Warn("the vectors of a write were not stored; left for the projection", "records", len(records), "error", err)
	}
}

// memoryVectorSet writes a vector ($3, of the model $4) and clears an earlier failure.
const memoryVectorSet = ` SET embedding = $3, embedding_model = $4, embed_error = NULL, embed_error_model = NULL, embed_attempts = 0, embed_retry_at = NULL`

// memoryCeilingGuard holds an update of memory_records to the rows within the tenant's external-model ceiling as it is now (D29): it may have been
// lowered while the text was embedded.
var memoryCeilingGuard = ` AND ` + sensitivityRankSQL("sensitivity") + ` <= ` + sensitivityRankSQL("coalesce((SELECT tp.external_model_ceiling FROM tenant_policies tp WHERE tp.tenant_id = memory_records.tenant_id), 'internal')")

// documentCeilingGuard is the same for a chunk, whose sensitivity is its document's: d is knowledge_documents (D102).
var documentCeilingGuard = ` AND ` + sensitivityRankSQL("d.sensitivity") + ` <= ` + sensitivityRankSQL("coalesce((SELECT tp.external_model_ceiling FROM tenant_policies tp WHERE tp.tenant_id = d.tenant_id), 'internal')")

// queueMemoryEmbedding queues what an embedding attempt of one memory record leaves, as queueChunkEmbedding does for a chunk (D83): the
// vector (clearing any earlier failure); a permanent failure, recorded with the model it was for, which counts the attempt and sets
// no retry time (the record is skipped until the model changes or an administrator clears it); or a transient failure, which counts an
// attempt and sets the time of the next one (10 s, doubling, at most an hour). Every write is guarded by the version that was embedded and by
// the ceiling of the moment.
func (s *Store) queueMemoryEmbedding(b *pgx.Batch, id string, version int, vec []float32, f embedFail, model string) {
	guard := ` WHERE id = $1 AND version = $2 AND erasure_id IS NULL AND status = 'active'` + memoryCeilingGuard
	// a failure is not written over a record that has its vector of this model meanwhile (the projection runs beside the backfill, D79),
	// as for a chunk: $model is the parameter after the others
	noVector := func(n int) string {
		return fmt.Sprintf(` AND (embedding IS NULL OR embedding_model IS DISTINCT FROM $%d)`, n)
	}
	switch {
	case vec != nil:
		b.Queue(`UPDATE memory_records`+memoryVectorSet+guard, id, version, vec, model)
	case f.Permanent:
		if s.OnEmbedFailure != nil {
			s.OnEmbedFailure("permanent")
		}
		b.Queue(`UPDATE memory_records SET embed_error = $3, embed_error_model = $4, embed_attempts = embed_attempts + 1, embed_retry_at = NULL`+guard+noVector(4), id, version, shortReason(f.Reason), model)
		if s.Log != nil {
			s.Log.Warn("a memory record cannot be embedded and is skipped", "record", id, "reason", shortReason(f.Reason))
		}
	default:
		kind := "transient"
		if embedding.Refused(f.Err) {
			kind = "refused"
			if s.Log != nil {
				s.Log.Error("the embedding endpoint is refusing requests (check its credential and address); records wait and are retried", "record", id, "error", shortReason(f.Reason))
			}
		}
		if s.OnEmbedFailure != nil {
			s.OnEmbedFailure(kind)
		}
		b.Queue(`UPDATE memory_records SET embed_attempts = embed_attempts + 1, embed_retry_at = now() + least(interval '1 hour', interval '10 seconds' * power(2, least(embed_attempts, 12)))`+guard+noVector(3), id, version, model)
		if s.Log != nil {
			s.Log.Warn("a memory record could not be embedded this time; it will be tried again", "record", id, "reason", shortReason(f.Reason))
		}
	}
}

// queueChunkEmbedding queues what an embedding attempt of one chunk leaves: the vector (clearing any earlier failure), a
// permanent failure recorded with the model it was for (the chunk is skipped until the model changes or an administrator
// clears it), or a transient failure that counts an attempt and sets the time of the next one (10 s, doubling, at most an hour).
func (s *Store) queueChunkEmbedding(b *pgx.Batch, doc string, seq int, vec []float32, f embedFail, model, text string) {
	// the backfill runs beside the projection (D79), and both write here: a write lands only if the chunk still holds exactly the text that was
	// embedded, no vector of this model is there yet, and its document may still be embedded: not erased, live, within the ceiling of now
	with := func(q string, n int) string { // n: how many parameters q has
		return q + fmt.Sprintf(` AND index_text = $%d AND (embedding IS NULL OR embedding_model IS DISTINCT FROM $%d)
			AND EXISTS (SELECT 1 FROM knowledge_documents d WHERE d.id = knowledge_chunks.document_id AND d.erasure_id IS NULL AND d.status IN ('active', 'superseded')`, n+1, n+2) + documentCeilingGuard + `)`
	}
	args := func(a ...any) []any { return append(a, text, model) }
	switch {
	case vec != nil:
		b.Queue(with(`UPDATE knowledge_chunks SET embedding = $3, embedding_model = $4, embed_error = NULL, embed_error_model = NULL, embed_attempts = 0, embed_retry_at = NULL WHERE document_id = $1 AND seq = $2`, 4), args(doc, seq, vec, model)...)
	case f.Permanent:
		if s.OnEmbedFailure != nil {
			s.OnEmbedFailure("permanent")
		}
		b.Queue(with(`UPDATE knowledge_chunks SET embed_error = $3, embed_error_model = $4 WHERE document_id = $1 AND seq = $2`, 4), args(doc, seq, shortReason(f.Reason), model)...)
		if s.Log != nil {
			s.Log.Warn("a chunk cannot be embedded and is skipped", "document", doc, "seq", seq, "reason", shortReason(f.Reason))
		}
	default:
		kind := "transient"
		if embedding.Refused(f.Err) {
			kind = "refused" // 401, 403, 404...: the embedder's credential or address, not the text
			if s.Log != nil {
				s.Log.Error("the embedding endpoint is refusing requests (check its credential and address); chunks wait and are retried", "document", doc, "error", shortReason(f.Reason))
			}
		}
		if s.OnEmbedFailure != nil {
			s.OnEmbedFailure(kind)
		}
		b.Queue(with(`UPDATE knowledge_chunks SET embed_attempts = embed_attempts + 1, embed_retry_at = now() + least(interval '1 hour', interval '10 seconds' * power(2, least(embed_attempts, 12))) WHERE document_id = $1 AND seq = $2`, 2), args(doc, seq)...)
		if s.Log != nil {
			s.Log.Warn("a chunk could not be embedded this time; it will be tried again", "document", doc, "seq", seq, "reason", shortReason(f.Reason))
		}
	}
}

// ClearEmbedErrors makes the chunks and memory records that were skipped for a permanent embedding error, or are waiting out a retry, eligible
// again at once (an administrator's way to retry after fixing the embedder or its input limit). It returns how many.
func (s *Store) ClearEmbedErrors(ctx context.Context, tenant, by string) (int, error) {
	n := 0
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE knowledge_chunks SET embed_error = NULL, embed_error_model = NULL, embed_attempts = 0, embed_retry_at = NULL WHERE embed_error IS NOT NULL OR embed_retry_at IS NOT NULL`)
		if err != nil {
			return err
		}
		chunks := int(tag.RowsAffected())
		tag, err = tx.Exec(ctx, `UPDATE memory_records SET embed_error = NULL, embed_error_model = NULL, embed_attempts = 0, embed_retry_at = NULL WHERE embed_error IS NOT NULL OR embed_retry_at IS NOT NULL`)
		if err != nil {
			return err
		}
		memories := int(tag.RowsAffected())
		n = chunks + memories
		return Audit(ctx, tx, tenant, by, "knowledge.embed_errors_cleared", "", map[string]any{"chunks": chunks, "memories": memories})
	})
	return n, err
}
