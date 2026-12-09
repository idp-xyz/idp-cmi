package integration

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/embedding"
)

// statusEmbedderAll answers every call with an HTTP status until it is fixed (D84, D85); it records the sizes of the calls.
type statusEmbedderAll struct {
	inner  embedding.Embedder
	status int
	mu     sync.Mutex
	fixed  bool
	sizes  []int
}

func (s *statusEmbedderAll) Model() string { return s.inner.Model() }
func (s *statusEmbedderAll) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	s.mu.Lock()
	s.sizes = append(s.sizes, len(texts))
	fixed := s.fixed
	s.mu.Unlock()
	if !fixed {
		return nil, &embedding.StatusError{Status: s.status}
	}
	return s.inner.Embed(ctx, texts)
}
func (s *statusEmbedderAll) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sizes)
}
func (s *statusEmbedderAll) fix() { s.mu.Lock(); s.fixed = true; s.mu.Unlock() }

func ownerConn(t *testing.T, e *env) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func count(t *testing.T, conn *pgx.Conn, q string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func writeMemories(e *env, n, from int) {
	for i := 0; i < n; i++ {
		e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", fmt.Sprintf("order:%d", from+i), "subject", "carol", fmt.Sprintf("record number %d about shipment %d", i, i*7), "internal", e.now.Add(time.Duration(i)*time.Second)))
	}
}

func ordersSource(e *env) {
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
}

// D84: an endpoint that answers 400 to everything (a wrong path or model, a proxy) must not mark every row permanently failed: when
// nothing in a pass succeeded and a failure is permanent, the probe text is embedded once, and if it fails too the endpoint is failing.
func TestAnEndpointThatAnswers400ToEverythingRecordsNothing(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	ordersSource(e)
	e.store.Embedder = nil
	writeMemories(e, 3, 100)
	e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://all400", "", "first paragraph alpha.\n\n# B\n\nsecond paragraph beta.\n\n# C\n\nthird paragraph gamma."))
	em := &statusEmbedderAll{inner: e.embedder, status: 400}
	e.store.Embedder = em
	ctx := context.Background()
	conn := ownerConn(t, e)
	if _, err := e.store.Project(ctx, 100); err == nil {
		t.Fatal("a pass in which the endpoint answered 400 to everything reported no error")
	}
	if _, err := e.store.BackfillEmbeddings(ctx, 100); err == nil {
		t.Fatal("a backfill in which the endpoint answered 400 to everything reported no error")
	}
	if n := count(t, conn, `SELECT (SELECT count(*) FROM memory_records WHERE embed_error IS NOT NULL) + (SELECT count(*) FROM knowledge_chunks WHERE embed_error IS NOT NULL)`); n != 0 {
		t.Fatalf("%d rows were marked permanently failed by a failing endpoint", n)
	}
	em.fix()
	if _, err := e.store.Project(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.BackfillEmbeddings(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := count(t, conn, `SELECT (SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL) + (SELECT count(*) FROM knowledge_chunks WHERE embedding IS NOT NULL)`); n != 6 {
		t.Fatalf("%d of 6 rows have a vector after the endpoint was fixed", n)
	}
}

// the same text alone, with a healthy endpoint: the probe passes, so the refusal is the text's and is recorded
func TestASingleBadTextWithAHealthyEndpointIsStillRecordedPermanently(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	e.store.Embedder = nil
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:200", "subject", "carol", badMemory+" alone", "internal", e.now))
	e.store.Embedder = &refusingEmbedder{inner: e.embedder}
	conn := ownerConn(t, e)
	if _, err := e.store.Project(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if s := readRefusalState(t, conn); s.badError == "" || s.badAttempts != 1 {
		t.Fatalf("%+v", s)
	}
}

// D85, D91: a transient batch error does not turn into one request per text: the probe text is sent, and if that fails too the endpoint
// is down and the pass stops. 200 events are 2 requests (the batch and the probe), 100 backfilled rows 2.
func TestAnOutageIsNotAmplifiedIntoOneRequestPerText(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	e.store.Embedder = nil
	writeMemories(e, 200, 1000)
	em := &statusEmbedderAll{inner: e.embedder, status: 503}
	e.store.Embedder = em
	ctx := context.Background()
	if _, err := e.store.Project(ctx, 200); err == nil {
		t.Fatal("no error from a dead endpoint")
	}
	if n := em.calls(); n > 2 {
		t.Fatalf("projecting 200 texts against a dead endpoint made %d requests (sizes %v), want at most 2 (the batch and the probe, D91)", n, em.sizes)
	}
	before := em.calls()
	if _, err := e.store.BackfillEmbeddings(ctx, 100); err == nil {
		t.Fatal("no error from a dead endpoint")
	}
	if n := em.calls() - before; n > 2 {
		t.Fatalf("backfilling 100 texts against a dead endpoint made %d requests, want at most 2", n)
	}
}

// the fallback is per batch: one bad text among 130 costs one batch of single requests, not 130
func TestTheFallbackToSingleTextsIsPerBatchOnly(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	e.store.Embedder = nil
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:300", "subject", "carol", badMemory+" first", "internal", e.now.Add(-time.Hour)))
	writeMemories(e, 129, 3000)
	r := &refusingEmbedder{inner: e.embedder}
	e.store.Embedder = r
	conn := ownerConn(t, e)
	if n, err := e.store.Project(context.Background(), 200); err != nil || n != 130 {
		t.Fatalf("%d %v", n, err)
	}
	sizes, _ := r.calls()
	singles := 0
	for _, n := range sizes {
		if n == 1 {
			singles++
		}
	}
	if singles > 66 { // 64 for the failing batch, the probe (D89) and the half-budget retry of the refused text (D90)
		t.Fatalf("%d single-text requests (sizes %v): the fallback went beyond the failing batch", singles, sizes)
	}
	if n := count(t, conn, `SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL`); n != 129 {
		t.Fatalf("%d good records have a vector", n)
	}
	if s := readRefusalState(t, conn); s.badError == "" {
		t.Fatalf("%+v", s)
	}
}

// the write path cuts a memory text to the budget as the projection does
func TestAMemoryTextIsCutAtWriteToo(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	m := &tokenLimitEmbedder{inner: e.embedder}
	e.store.Embedder = m
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:400", "subject", "carol", strings.Repeat("记", 5000), "internal", e.now))
	if m.longest == 0 || m.longest > 1800 || m.refused != 0 {
		t.Fatalf("the write path sent a text of %d runes (refused %d), want at most 1800", m.longest, m.refused)
	}
	if n := count(t, ownerConn(t, e), `SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL`); n != 1 {
		t.Fatalf("the record has no vector at write: %d", n)
	}
}

// D86: the budget is in estimated tokens: 1 per CJK, Hangul or kana rune, 1 per 4 other bytes. 6000 English characters are about 1500
// tokens and go whole.
func TestAnEnglishMemoryTextOfSixThousandCharactersIsSentWhole(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	e.store.Embedder = nil
	text := strings.Repeat("abcdefg ", 750)
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:500", "subject", "carol", text, "internal", e.now))
	m := &tokenLimitEmbedder{inner: e.embedder}
	e.store.Embedder = m
	if _, err := e.store.Project(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if m.longest != len([]rune(text)) {
		t.Fatalf("the text of %d runes was sent as %d", len([]rune(text)), m.longest)
	}
}

// raceEmbedder gives the record a vector of this model while the embedder is "working" (the projection and the backfill run side by
// side, D79) and then refuses the text.
type raceEmbedder struct {
	inner embedding.Embedder
	conn  *pgx.Conn
	err   error
}

func (r *raceEmbedder) Model() string { return r.inner.Model() }
func (r *raceEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, t := range texts {
		if strings.Contains(t, badMemory) {
			_, e := r.conn.Exec(ctx, `UPDATE memory_records SET embedding = (SELECT embedding FROM memory_records WHERE embedding IS NOT NULL LIMIT 1), embedding_model = $1 WHERE content LIKE '%`+badMemory+`%'`, r.inner.Model())
			if e != nil {
				return nil, e
			}
			if len(texts) > 1 { // a batch is refused for its content, so that the texts are tried one by one; alone the text meets r.err
				return nil, &embedding.StatusError{Status: 413}
			}
			return nil, r.err
		}
	}
	return r.inner.Embed(ctx, texts)
}

// a failure is not written over a record that has its vector meanwhile (as for a chunk)
func TestAFailureIsNotRecordedOnARecordThatGotItsVectorMeanwhile(t *testing.T) {
	for name, status := range map[string]int{"permanent": 413, "transient": 503} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			ordersSource(e)
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:600", "subject", "carol", "a good record with a vector", "internal", e.now))
			e.store.Embedder = nil
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:601", "subject", "carol", badMemory+" raced", "internal", e.now.Add(time.Second)))
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:602", "subject", "carol", "another good record still waiting", "internal", e.now.Add(2*time.Second)))
			conn := ownerConn(t, e)
			e.store.Embedder = &raceEmbedder{inner: e.embedder, conn: conn, err: &embedding.StatusError{Status: status}}
			if _, err := e.store.BackfillEmbeddings(context.Background(), 100); err != nil && status == 413 {
				t.Fatal(err)
			}
			var withError, attempts int
			var hasVector bool
			if err := conn.QueryRow(context.Background(), `SELECT (embed_error IS NOT NULL)::int, embed_attempts, embedding IS NOT NULL FROM memory_records WHERE content LIKE '%`+badMemory+`%'`).Scan(&withError, &attempts, &hasVector); err != nil {
				t.Fatal(err)
			}
			if !hasVector || withError != 0 || attempts != 0 {
				t.Fatalf("a failure was written over a record that has its vector: error=%d attempts=%d vector=%v", withError, attempts, hasVector)
			}
		})
	}
}
