package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
	"idp-cmi/internal/embedding"
)

// Query is one retrieval: the lexical query, the query vector (with the model that made it), the
// entity filter ("type:id" keys, any-of), whether flagged content may be returned, and the limit per
// retriever. Either TSQuery or Vector may be empty.
type Query struct {
	TSQuery        string
	Vector         []float32
	Model          string
	Entities       []string
	IncludeFlagged bool
	Limit          int
	AsOf           *cmi.AsOf // a bitemporal view instead of "now" (D25)
	// KnowledgeBases and DocTypes narrow the knowledge items to those bases (by name) and document types; empty = no filter.
	// They narrow what is visible, never widen it (D71).
	KnowledgeBases []string
	DocTypes       []string
}

// Hit is how a retriever matched: lexical rank (ts_rank), semantic rank (cosine) and the summary.
type Hit struct {
	Lexical  float64
	Semantic float64
	Match    string
}

func (h *Hit) merge(other Hit) {
	if other.Lexical > h.Lexical {
		h.Lexical = other.Lexical
	}
	if other.Semantic > h.Semantic {
		h.Semantic = other.Semantic
	}
	switch {
	case h.Lexical > 0 && h.Semantic > 0:
		h.Match = cmi.MatchBoth
	case h.Semantic > 0:
		h.Match = cmi.MatchSemantic
	default:
		h.Match = cmi.MatchLexical
	}
}

// excludeSQL drops rows of the sources a PDP obligation excludes (D23); $param is a text[].
func excludeSQL(param string) string {
	return ` AND NOT (s.name = ANY(` + param + `::text[]))`
}

func excluded(v Visibility) []string {
	if v.ExcludeSources == nil {
		return []string{}
	}
	return v.ExcludeSources
}

// cmiAliasSQL is the alias "me" of the caller's own personal base, which a request may name as an upload's uri does (D53, D71).
const cmiAliasSQL = `'` + cmi.PersonalAlias + `'`

// baseDocTypeSQL keeps knowledge rows in the named bases and of the named document types ($kb and $dt are text[] parameters;
// an empty array = no filter).
func baseDocTypeSQL(kb, dt string) string {
	return ` AND (cardinality(` + kb + `::text[]) = 0 OR EXISTS (SELECT 1 FROM knowledge_bases kbn WHERE kbn.id = d.knowledge_base_id AND (kbn.name = ANY(` + kb + `) OR (` + cmiAliasSQL + ` = ANY(` + kb + `) AND kbn.scope_kind = 'subject' AND kbn.scope_id = $1))))` +
		` AND (cardinality(` + dt + `::text[]) = 0 OR d.doc_type = ANY(` + dt + `))`
}

func orEmpty(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// entityFilterSQL keeps rows that reference any of the requested entities (no entities = no filter).
// $kind is the object kind, $col the object id column, $n the text[] parameter.
func entityFilterSQL(kind, col, param string) string {
	return ` AND (cardinality(` + param + `::text[]) = 0 OR EXISTS (SELECT 1 FROM entity_refs e WHERE e.object_kind = '` + kind + `' AND e.object_id = ` + col +
		` AND (e.entity_type || ':' || e.entity_id) = ANY(` + param + `::text[])))`
}

// entitiesSQL is the aggregated entity list of an object as a JSON text column.
func entitiesSQL(kind, col string) string {
	return `(SELECT coalesce(json_agg(json_build_object('type', e.entity_type, 'id', e.entity_id) ORDER BY e.entity_type, e.entity_id), '[]')::text FROM entity_refs e WHERE e.object_kind = '` + kind + `' AND e.object_id = ` + col + `)`
}

func decodeEntities(raw string) []cmi.Entity {
	var out []cmi.Entity
	_ = json.Unmarshal([]byte(raw), &out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func insertEntities(ctx context.Context, tx pgx.Tx, tenant, kind, id string, es []cmi.Entity) error {
	if len(es) == 0 {
		return nil
	}
	b := &pgx.Batch{}
	for _, e := range es {
		b.Queue(`INSERT INTO entity_refs (tenant_id, object_kind, object_id, entity_type, entity_id) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, tenant, kind, id, e.Type, e.ID)
	}
	return tx.SendBatch(ctx, b).Close()
}

// embed vectorizes texts with the store's embedder; nil (and no error) when none is configured or
// the endpoint fails - the write goes through without vectors and the backfill fills them later.
// The requests are split by embedding.EmbedAll (at most embedding.MaxBatch texts each).
func (s *Store) embed(ctx context.Context, texts []string) ([][]float32, string) {
	if s.Embedder == nil || len(texts) == 0 {
		return nil, ""
	}
	out, err := embedding.EmbedAll(ctx, s.Embedder, texts)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("embedding failed; rows left for the backfill", "error", err)
		}
		return nil, ""
	}
	return out, s.Embedder.Model()
}

// noteEndpointDown says, when the embedder answered every text with a refusal of the caller (401, 403, 404...), that it is
// refusing: a log line at error level and the "refused" count, so the outage is seen rather than only retried.
func (s *Store) noteEndpointDown(err error) {
	if !embedding.Refused(err) {
		return
	}
	if s.Log != nil {
		s.Log.Error("the embedding endpoint is refusing requests (check its credential and address); rows wait for the next round", "error", err)
	}
	if s.OnEmbedFailure != nil {
		s.OnEmbedFailure("refused")
	}
}

// embedFail is why one text could not be embedded. Permanent is an input error (the endpoint refused the text itself: it
// will refuse it again); anything else is transient and the text is tried again later (D58).
type embedFail struct {
	Reason    string
	Permanent bool
	Err       error
}

// embedEach embeds texts so that one text the embedder cannot take does not keep the others from being embedded, and so that a
// failing endpoint is never mistaken for a failing text (D91, which replaces the mechanics of D84, D85, D88 and D89). One rule decides
// between "endpoint fault" and "item fault": the fixed probe text, never a member's text. originals[i] is the text of texts[i] before
// it was cut when it is a memory text (it gets one more try at half the budget after a 413, D90), "" for a chunk.
//
//	A. A batch of at most embedding.MaxBatch is sent. On success its vectors are kept.
//	B. The batch fails transiently (no answer, 5xx, a timeout, 401, 403, 429...) or returns the wrong number of vectors: the probe text
//	   is sent. If that fails it is an endpoint fault: nothing is recorded for the batch and the pass stops. If it works, go per text.
//	C. Per text (also after a permanent batch error: 400, 413, 422): each text's own answer decides: a vector; a transient failure
//	   (attempts and retry time); a permanent one (after the half-budget try for a memory text).
//	D. The probe is sent again when 3 single texts in a row have failed, whatever the class, with no success between, and also before
//	   the failures of a batch in which nothing succeeded are recorded (a lone refused text is not taken for the endpoint's fault). A
//	   failing probe is an endpoint fault: the failures of this batch are discarded and the pass stops. This covers an endpoint that
//	   answers 400 to everything, and a quota or an outage that starts in the middle of a pass.
//	E. The first endpoint fault ends the call. The vectors of the batches (and texts) that succeeded before it are returned with
//	   the error; a text that is neither in vecs nor has a failure in fails was not attempted or not decided (settled says which),
//	   and nothing is recorded for it. The failures of a batch are kept aside and recorded only when the batch ends without an endpoint fault.
func (s *Store) embedEach(ctx context.Context, texts, originals []string) (vecs [][]float32, fails []embedFail, err error) {
	vecs = make([][]float32, len(texts))
	fails = make([]embedFail, len(texts))
	for from := 0; from < len(texts); from += embedding.MaxBatch {
		to := min(from+embedding.MaxBatch, len(texts))
		if err := s.embedBatch(ctx, texts, originals, vecs, fails, from, to); err != nil {
			return vecs, fails, err
		}
	}
	return vecs, fails, nil
}

// settled says whether embedEach reached a result for texts[i]: a vector or a recorded failure.
func settled(vecs [][]float32, fails []embedFail, i int) bool {
	return vecs[i] != nil || fails[i].Err != nil
}

func is413(err error) bool {
	var se *embedding.StatusError
	return errors.As(err, &se) && se.Status == 413
}

// consecutiveFailuresBeforeProbe is D91's D: how many single texts in a row may fail before the endpoint is asked for the probe text.
const consecutiveFailuresBeforeProbe = 3

func (s *Store) embedBatch(ctx context.Context, texts, originals []string, vecs [][]float32, fails []embedFail, from, to int) error {
	got, berr := s.Embedder.Embed(ctx, texts[from:to])
	if berr == nil && len(got) == to-from { // A
		copy(vecs[from:to], got)
		return nil
	}
	wrong := berr == nil
	if wrong {
		berr = errors.New("the embedder returned the wrong number of vectors")
	}
	n := to - from
	probed := false                          // a probe has passed since the last success of this batch
	if wrong || !embedding.Permanent(berr) { // B
		if perr := s.probeEndpoint(ctx); perr != nil {
			return perr
		}
		probed = true
	}
	buffer := make([]embedFail, n) // C: the failures of this batch, recorded only if it ends without an endpoint fault
	succeeded, consecutive := 0, 0
	for i := from; i < to; i++ {
		var one [][]float32
		var e error
		if n == 1 && !wrong && embedding.Permanent(berr) {
			e = berr // the batch was the text alone
		} else {
			one, e = s.Embedder.Embed(ctx, []string{texts[i]})
		}
		if e != nil && originals[i] != "" && is413(e) { // a memory text the server refuses for its length: once more at half the budget (D90)
			one, e = s.Embedder.Embed(ctx, []string{s.memoryIndexTextAt(originals[i], 2)})
		}
		if e == nil && len(one) != 1 {
			e = errors.New("the embedder returned no vector")
		}
		if e == nil {
			vecs[i] = one[0]
			succeeded++
			consecutive, probed = 0, false
			continue
		}
		buffer[i-from] = embedFail{Reason: e.Error(), Permanent: embedding.Permanent(e), Err: e}
		if consecutive++; consecutive >= consecutiveFailuresBeforeProbe { // D
			if perr := s.probeEndpoint(ctx); perr != nil {
				return perr
			}
			consecutive, probed = 0, true
		}
	}
	if succeeded == 0 && !probed { // D: nothing succeeded in this batch and no probe has vouched for the endpoint since
		if perr := s.probeEndpoint(ctx); perr != nil {
			return perr
		}
	}
	for i := from; i < to; i++ {
		if buffer[i-from].Err != nil {
			fails[i] = buffer[i-from]
		}
	}
	return nil
}

// probeEndpoint embeds the fixed probe text: nil when the endpoint takes it.
func (s *Store) probeEndpoint(ctx context.Context) error {
	one, perr := s.Embedder.Embed(ctx, []string{embedding.ProbeText})
	if perr == nil && len(one) != 1 {
		perr = errors.New("the embedder returned no vector for the probe text")
	}
	if perr == nil {
		return nil
	}
	s.noteEndpointDown(perr)
	if s.Log != nil {
		s.Log.Warn("a text was refused and the probe text is refused too: the endpoint is failing, nothing is recorded", "error", shortReason(perr.Error()))
	}
	return perr
}

var _ embedding.Embedder = (*embedding.Fake)(nil)
