package integration

import (
	"context"
	"crypto/sha256"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/embedding"
)

// D93: the vector of a row is the vector of ITS text. The error matrix (embed_matrix_test.go) counts vectors and requests; nothing there
// looked at which vector a row got, so a shifted index in a fallback or a batch, or a probe vector written to a row, would have passed.
// Here the embedder is a hash: the vector of a text is a unit vector derived from the SHA-256 of the text, so a vector says which text it came
// from. After every scenario each row's stored vector must equal fake(its own index text) (fake(the cut text) for a half-budget retry), and
// the probe text's vector must be on no row.

// hashVector is the unit vector of a text: 64 components from two SHA-256 blocks.
func hashVector(text string) []float32 {
	a := sha256.Sum256([]byte(text))
	b := sha256.Sum256(a[:])
	v := make([]float32, 0, 64)
	for _, x := range append(a[:], b[:]...) {
		v = append(v, float32(int(x))-127.5)
	}
	return embedding.Normalize(v)
}

// hashEmbedder embeds with hashVector and remembers every text it embedded successfully.
type hashEmbedder struct {
	mu       sync.Mutex
	embedded map[string]bool
}

func newHashEmbedder() *hashEmbedder { return &hashEmbedder{embedded: map[string]bool{}} }

func (h *hashEmbedder) Model() string { return "hash-fake" }
func (h *hashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = hashVector(t)
		h.embedded[t] = true
	}
	return out, nil
}

// lengthLimited answers 413 to a text of more than limit runes (the probe excepted), as longTextEmbedder does, over any inner embedder.
type lengthLimited struct {
	inner embedding.Embedder
	limit int
}

func (l *lengthLimited) Model() string { return l.inner.Model() }
func (l *lengthLimited) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, t := range texts {
		if len([]rune(t)) > l.limit && t != embedding.ProbeText {
			return nil, &embedding.StatusError{Status: 413}
		}
	}
	return l.inner.Embed(ctx, texts)
}

type storedRow struct {
	table, id, text string
	vec             []float32
}

// storedRows reads every row with a vector, with the text that was to be embedded (memory content, chunk index text).
func storedRows(t *testing.T, conn *pgx.Conn) (withVec, all []storedRow) {
	t.Helper()
	for _, q := range []struct{ table, sql string }{
		{"memory_records", `SELECT id::text, content, embedding FROM memory_records ORDER BY created_at, id`},
		{"knowledge_chunks", `SELECT document_id::text || '/' || seq, index_text, embedding FROM knowledge_chunks ORDER BY document_id, seq`},
	} {
		rows, err := conn.Query(context.Background(), q.sql)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			r := storedRow{table: q.table}
			if err := rows.Scan(&r.id, &r.text, &r.vec); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			all = append(all, r)
			if r.vec != nil {
				withVec = append(withVec, r)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return
}

// assertOwnVectors: every stored vector is the hash of the row's own text (or, for a text cut at half the budget, of a strict prefix
// of it that the embedder was given), and none is the probe text's. It returns how many rows have a vector.
func assertOwnVectors(t *testing.T, conn *pgx.Conn, h *hashEmbedder) int {
	t.Helper()
	withVec, _ := storedRows(t, conn)
	probe := hashVector(embedding.ProbeText)
	for _, r := range withVec {
		if c := embedding.Cosine(r.vec, probe); c > 0.999 {
			t.Fatalf("%s %s holds the probe text's vector (cosine %.4f)", r.table, r.id, c)
		}
		own := embedding.Cosine(r.vec, hashVector(r.text))
		if own > 0.9999 {
			continue
		}
		// the half-budget retry (D90): the vector of a cut of the text, which the embedder was given
		ok := false
		h.mu.Lock()
		for sent := range h.embedded {
			if len(sent) > 0 && len(sent) < len(r.text) && strings.HasPrefix(r.text, sent) && embedding.Cosine(r.vec, hashVector(sent)) > 0.9999 {
				ok = true
				break
			}
		}
		h.mu.Unlock()
		if !ok {
			t.Fatalf("%s %s: the stored vector is not the vector of its own text %q (cosine to it %.4f)", r.table, r.id, shorten(r.text), own)
		}
	}
	return len(withVec)
}

func shorten(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

func TestEveryRowHoldsTheVectorOfItsOwnText(t *testing.T) {
	type scenario struct {
		name  string
		total int
		bad   int // index of the marked text, -1: none
		setup func(m *matrixEmbedder)
		// wantVectors: how many rows must have a vector after the first pass (-1: any number, they are only checked for correctness)
		want func(total int) int
		fix  bool // the endpoint is fixed and a second pass must complete every row with its own vector
	}
	scenarios := []scenario{
		{name: "all OK, three batches of 64", total: 130, bad: -1, setup: func(m *matrixEmbedder) {}, want: func(n int) int { return n }},
		{name: "one text always 500: the batch falls back to single texts", total: 130, bad: 66, setup: func(m *matrixEmbedder) { m.badStatus = 500 }, want: func(n int) int { return n - 1 }},
		{name: "one text always 413 in the first batch", total: 130, bad: 3, setup: func(m *matrixEmbedder) { m.badStatus = 413 }, want: func(n int) int { return n - 1 }},
		{name: "one text always 413, the last", total: 130, bad: 129, setup: func(m *matrixEmbedder) { m.badStatus = 413 }, want: func(n int) int { return n - 1 }},
		{name: "outage after the first batch: buffered failures are not recorded", total: 130, bad: -1, fix: true, setup: func(m *matrixEmbedder) { m.allStatus, m.okRequests = 503, 1 }, want: func(n int) int { return 64 }},
		{name: "storm: the probe answers, every member text 503", total: 130, bad: -1, fix: true, setup: func(m *matrixEmbedder) { m.allStatus, m.exceptProbe = 503, true }, want: func(n int) int { return 0 }},
		{name: "quota ends on the last texts of a batch going text by text", total: 130, bad: 0, fix: true, setup: func(m *matrixEmbedder) { m.badStatus, m.allStatus, m.okRequests = 413, 400, 1+64-2 }, want: func(n int) int { return -1 }},
		{name: "15% random 400s", total: 70, bad: 5, setup: func(m *matrixEmbedder) { m.badStatus, m.rate, m.rng = 400, 0.15, rand.New(rand.NewSource(2)) }, want: func(n int) int { return -1 }},
	}
	for _, kind := range []string{"memory", "chunks", "mixed"} {
		for _, pass := range []string{"projection", "backfill"} {
			for _, sc := range scenarios {
				kind, pass, sc := kind, pass, sc
				t.Run(kind+"/"+pass+"/"+sc.name, func(t *testing.T) {
					e := newEnv(t)
					kbSources(e)
					ordersSource(e)
					seedMatrix(t, e, kind, sc.total, sc.bad)
					h := newHashEmbedder()
					m := newMatrixEmbedder(h)
					sc.setup(m)
					e.store.Embedder = m
					conn := ownerConn(t, e)
					_, n, _ := matrixCounts(t, conn)
					_ = runPass(e, pass)
					got := assertOwnVectors(t, conn, h)
					if want := sc.want(n); want >= 0 && got != want {
						t.Fatalf("%d rows have a vector, want %d", got, want)
					}
					if sc.fix || sc.bad < 0 {
						m.fix()
						for _, q := range []string{`UPDATE memory_records SET embed_retry_at = NULL`, `UPDATE knowledge_chunks SET embed_retry_at = NULL`} {
							if _, err := conn.Exec(context.Background(), q); err != nil {
								t.Fatal(err)
							}
						}
						for round := 0; round < 3; round++ { // the projection's events of a settled first pass are done: the backfill finishes
							if err := runPass(e, "backfill"); err != nil {
								t.Fatalf("after the fix: %v", err)
							}
						}
						if all := assertOwnVectors(t, conn, h); all != n && sc.bad < 0 {
							t.Fatalf("after the fix %d of %d rows have a vector", all, n)
						}
					}
				})
			}
		}
	}
}

// the half-budget retry (D90): a long memory text refused with 413 is embedded again cut at half; the row holds the vector of that cut, never of the
// whole text, never of the probe, and the other rows of the pass keep their own.
func TestAHalfBudgetRetryStoresTheVectorOfTheCutText(t *testing.T) {
	for _, pass := range []string{"projection", "backfill"} {
		t.Run(pass, func(t *testing.T) {
			e := newEnv(t)
			ordersSource(e)
			e.store.Embedder = nil
			writeMemories(e, 5, 700)
			long := strings.Repeat("abcdefg ", 875) // 7000 characters: sent whole, refused over 4000
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:951", "subject", "carol", long, "internal", e.now.Add(time.Hour)))
			writeMemories(e, 5, 800)
			h := newHashEmbedder()
			e.store.Embedder = &lengthLimited{inner: h, limit: 4000}
			conn := ownerConn(t, e)
			if err := runPass(e, pass); err != nil {
				t.Fatal(err)
			}
			if n := assertOwnVectors(t, conn, h); n != 11 {
				t.Fatalf("%d rows have a vector, want 11", n)
			}
			var cut []float32
			if err := conn.QueryRow(context.Background(), `SELECT embedding FROM memory_records WHERE content = $1`, long).Scan(&cut); err != nil || cut == nil {
				t.Fatalf("the long text has no vector: %v", err)
			}
			if c := embedding.Cosine(cut, hashVector(long)); c > 0.999 {
				t.Fatal("the long text holds the vector of the whole text, which the embedder refused")
			}
		})
	}
}

// countingEmbedder counts the texts it is asked to embed.
type countingEmbedder struct {
	inner embedding.Embedder
	mu    sync.Mutex
	texts int
}

func (c *countingEmbedder) Model() string { return c.inner.Model() }
func (c *countingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c.mu.Lock()
	c.texts += len(texts)
	c.mu.Unlock()
	return c.inner.Embed(ctx, texts)
}
func (c *countingEmbedder) n() int { c.mu.Lock(); defer c.mu.Unlock(); return c.texts }

// D93: the backfill does not embed a row whose projection event is still waiting: the projection ticks at the same moment and would embed it
// too (twice the work for every new row). A row whose event has waited longer than the grace (a stuck event) is the backfill's again.
func TestTheBackfillLeavesRowsWithAWaitingProjectionEventToTheProjection(t *testing.T) {
	e := newEnv(t)
	e.store.ProjectionGrace = 0 // the default: ten minutes
	kbSources(e)
	ordersSource(e)
	seedMatrix(t, e, "mixed", 20, -1) // written with no embedder: every row has an unprocessed event
	h := newHashEmbedder()
	c := &countingEmbedder{inner: h}
	e.store.Embedder = c
	conn := ownerConn(t, e)
	if n := count(t, conn, `SELECT count(*) FROM projection_events WHERE processed_at IS NULL`); n != 20 {
		t.Fatalf("%d waiting events, want 20", n)
	}
	got, err := e.store.BackfillEmbeddings(context.Background(), 100)
	if err != nil || got != 0 || c.n() != 0 {
		t.Fatalf("the backfill took rows that wait for the projection: n=%d texts=%d err=%v", got, c.n(), err)
	}
	// the projection embeds them once, and the backfill then finds nothing to do
	if _, err := e.store.Project(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if c.n() != 20 {
		t.Fatalf("the projection embedded %d texts, want 20", c.n())
	}
	if got, err := e.store.BackfillEmbeddings(context.Background(), 100); err != nil || got != 0 || c.n() != 20 {
		t.Fatalf("the backfill embedded again: n=%d texts=%d err=%v", got, c.n(), err)
	}
	if n := assertOwnVectors(t, conn, h); n != 20 {
		t.Fatalf("%d rows have a vector, want 20", n)
	}
	// a stuck event: the row has waited longer than the grace, so the backfill takes it
	e2 := newEnv(t)
	e2.store.ProjectionGrace = 0
	kbSources(e2)
	ordersSource(e2)
	seedMatrix(t, e2, "mixed", 6, -1)
	c2 := &countingEmbedder{inner: newHashEmbedder()}
	e2.store.Embedder = c2
	conn2 := ownerConn(t, e2)
	if _, err := conn2.Exec(context.Background(), `UPDATE projection_events SET created_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if got, err := e2.store.BackfillEmbeddings(context.Background(), 100); err != nil || got != 6 {
		t.Fatalf("the backfill left rows whose event is stuck: n=%d err=%v", got, err)
	}
}

// D93: a changed model identity (the platform sets embedding.model to carry the server's version) makes every row without a vector of the new identity
// eligible: the backfill re-embeds all of them, and until a row is done the vector search does not use its old vector (it filters on the identity).
func TestAChangedModelIdentityReEmbedsEveryRow(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	ordersSource(e)
	seedMatrix(t, e, "mixed", 30, -1)
	h := newHashEmbedder()
	e.store.Embedder = h
	conn := ownerConn(t, e)
	if _, err := e.store.Project(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := count(t, conn, `SELECT count(*) FROM (SELECT embedding_model FROM memory_records UNION ALL SELECT embedding_model FROM knowledge_chunks) x WHERE embedding_model = 'hash-fake'`); n != 30 {
		t.Fatalf("%d rows under the first identity, want 30", n)
	}
	e.store.Embedder = &renamed{inner: h, name: "hash-fake+tei1.10"}
	for i := 0; i < 3; i++ {
		if _, err := e.store.BackfillEmbeddings(context.Background(), 12); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, conn, `SELECT count(*) FROM (SELECT embedding_model FROM memory_records UNION ALL SELECT embedding_model FROM knowledge_chunks) x WHERE embedding_model = 'hash-fake+tei1.10'`); n != 30 {
		t.Fatalf("%d rows under the new identity after the backfill, want 30", n)
	}
	if n := count(t, conn, `SELECT count(*) FROM (SELECT embedding_model FROM memory_records UNION ALL SELECT embedding_model FROM knowledge_chunks) x WHERE embedding_model = 'hash-fake'`); n != 0 {
		t.Fatalf("%d rows kept the old identity", n)
	}
}

type renamed struct {
	inner embedding.Embedder
	name  string
}

func (r *renamed) Model() string { return r.name }
func (r *renamed) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return r.inner.Embed(ctx, texts)
}
