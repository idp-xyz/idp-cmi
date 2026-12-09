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

// refusingEmbedder behaves like the embedding server of the platform: a batch of more than 64 texts is refused (413), and so is
// any call that holds the text marked badMemory (413, or while transient is set 413 for a batch and 503 for the text alone). It records the size of every call.
type refusingEmbedder struct {
	inner     embedding.Embedder
	model     string
	mu        sync.Mutex
	sizes     []int
	badCalls  int
	transient bool
}

const badMemory = "BADMEMORYTEXT"

func (r *refusingEmbedder) Model() string {
	if r.model != "" {
		return r.model
	}
	return r.inner.Model()
}

func (r *refusingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	r.mu.Lock()
	r.sizes = append(r.sizes, len(texts))
	bad := false
	for _, t := range texts {
		if strings.Contains(t, badMemory) {
			bad = true
		}
	}
	if bad {
		r.badCalls++
	}
	transient := r.transient
	r.mu.Unlock()
	if len(texts) > 64 {
		return nil, &embedding.StatusError{Status: 413}
	}
	if bad {
		if transient && len(texts) == 1 { // a batch with the text is refused for its content; alone, the text meets a busy server (D85: a 503 on a batch is not retried text by text)
			return nil, &embedding.StatusError{Status: 503}
		}
		return nil, &embedding.StatusError{Status: 413}
	}
	return r.inner.Embed(ctx, texts)
}

func (r *refusingEmbedder) calls() (sizes []int, bad int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.sizes...), r.badCalls
}

// refusalWorld writes, with no embedder, three good memories, one memory the embedder will refuse and a document of three chunks;
// then it gives the store the refusing embedder.
func refusalWorld(t *testing.T) (*env, *refusingEmbedder, *pgx.Conn) {
	t.Helper()
	e := newEnv(t)
	kbSources(e)
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
	e.store.Embedder = nil
	for i, text := range []string{"good memory alpha about pickups", badMemory + " an episodic record the server refuses", "good memory beta about depots", "good memory gamma about invoices"} {
		e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", fmt.Sprintf("order:%d", 7000+i), "subject", "carol", text, "internal", e.now))
	}
	e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://refusal", "",
		"first paragraph alpha.\n\n# B\n\nsecond paragraph beta.\n\n# C\n\nthird paragraph gamma."))
	r := &refusingEmbedder{inner: e.embedder}
	e.store.Embedder = r
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return e, r, conn
}

type refusalState struct {
	chunksWithVector, memoriesWithVector int
	badAttempts                          int
	badError, badErrorModel              string
	badHasVector, badHasRetry            bool
	processedEvents, pendingEvents       int
}

func readRefusalState(t *testing.T, conn *pgx.Conn) refusalState {
	t.Helper()
	ctx := context.Background()
	var s refusalState
	if err := conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE embedding IS NOT NULL) FROM knowledge_chunks`).Scan(&s.chunksWithVector); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE embedding IS NOT NULL) FROM memory_records WHERE content NOT LIKE '%`+badMemory+`%'`).Scan(&s.memoriesWithVector); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT embed_attempts, coalesce(embed_error, ''), coalesce(embed_error_model, ''), embedding IS NOT NULL, embed_retry_at IS NOT NULL FROM memory_records WHERE content LIKE '%`+badMemory+`%'`).
		Scan(&s.badAttempts, &s.badError, &s.badErrorModel, &s.badHasVector, &s.badHasRetry); err != nil {
		t.Fatalf("the memory record carries no embedding bookkeeping: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE processed_at IS NOT NULL), count(*) FILTER (WHERE processed_at IS NULL) FROM projection_events`).Scan(&s.processedEvents, &s.pendingEvents); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestARefusedMemoryTextDoesNotStopChunkVectors(t *testing.T) {
	e, _, conn := refusalWorld(t)
	n, err := e.store.Project(context.Background(), 100)
	if err != nil {
		t.Fatalf("a refused memory text failed the whole pass: %v", err)
	}
	s := readRefusalState(t, conn)
	if s.chunksWithVector != 3 || s.memoriesWithVector != 3 {
		t.Fatalf("the others were not projected: %d chunks, %d good memories with a vector (n=%d)", s.chunksWithVector, s.memoriesWithVector, n)
	}
	if s.badHasVector || s.badError == "" || s.badErrorModel == "" || s.badAttempts != 1 {
		t.Fatalf("the refused memory record: %+v", s)
	}
	if s.pendingEvents != 0 {
		t.Fatalf("%d events were left pending", s.pendingEvents)
	}
}

func TestATransientMemoryFailureCarriesItsAttemptsAndRetryTime(t *testing.T) {
	e, r, conn := refusalWorld(t)
	r.transient = true
	if _, err := e.store.Project(context.Background(), 100); err != nil {
		t.Fatalf("a memory text that failed once: %v", err)
	}
	s := readRefusalState(t, conn)
	if s.chunksWithVector != 3 || s.memoriesWithVector != 3 {
		t.Fatalf("the others were not projected: %+v", s)
	}
	if s.badError != "" || s.badAttempts != 1 || !s.badHasRetry {
		t.Fatalf("a 503 must count an attempt and set the retry time, not be permanent: %+v", s)
	}
	// it waits out the backoff, then is tried again
	_, before := r.calls()
	if n, err := e.store.BackfillEmbeddings(context.Background(), 100); err != nil || n != 0 {
		t.Fatalf("tried inside its backoff: %d %v", n, err)
	}
	if _, after := r.calls(); after != before {
		t.Fatal("the embedder was called inside the backoff")
	}
	r.transient = false
	if _, err := conn.Exec(context.Background(), `UPDATE memory_records SET embed_retry_at = now() - interval '1 second' WHERE embed_retry_at IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.BackfillEmbeddings(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	s = readRefusalState(t, conn)
	if s.badError == "" || s.badHasRetry {
		t.Fatalf("after the retry the text is refused for good: %+v", s)
	}
}

func TestTheBackfillStillEmbedsChunksWhenAMemoryTextIsRefused(t *testing.T) {
	e, _, conn := refusalWorld(t)
	n, err := e.store.BackfillEmbeddings(context.Background(), 100)
	if err != nil {
		t.Fatalf("a refused memory text failed the backfill: %v", err)
	}
	s := readRefusalState(t, conn)
	if s.chunksWithVector != 3 || s.memoriesWithVector != 3 {
		t.Fatalf("%d chunks, %d good memories with a vector (n=%d)", s.chunksWithVector, s.memoriesWithVector, n)
	}
	if s.badHasVector || s.badError == "" || s.badAttempts != 1 {
		t.Fatalf("the refused memory record: %+v", s)
	}
}

// the policy for a text that can never fit: the server's refusal of the text itself (400, 413, 422) is permanent at once, as for a
// chunk (D58): recorded with the model, skipped by every later pass, tried again when the model changes or an administrator clears it.
func TestAMemoryTextThatCanNeverFitIsSkippedUntilTheModelChanges(t *testing.T) {
	e, r, conn := refusalWorld(t)
	ctx := context.Background()
	if _, err := e.store.Project(ctx, 100); err != nil {
		t.Fatal(err)
	}
	_, bad := r.calls()
	for i := 0; i < 3; i++ {
		if n, err := e.store.BackfillEmbeddings(ctx, 100); err != nil || n != 0 {
			t.Fatalf("pass %d: %d %v", i, n, err)
		}
	}
	if _, after := r.calls(); after != bad {
		t.Fatalf("the refused text was sent again (%d calls, was %d)", after, bad)
	}
	// an administrator clears it: it is tried again (and refused again)
	if n, err := e.store.ClearEmbedErrors(ctx, e.tenantA, "alice"); err != nil || n < 1 {
		t.Fatalf("cleared %d %v", n, err)
	}
	var auditChunks, auditMemories string
	if err := conn.QueryRow(ctx, `SELECT coalesce(detail->>'chunks', 'missing'), coalesce(detail->>'memories', 'missing') FROM audit_events WHERE action = 'knowledge.embed_errors_cleared' ORDER BY at DESC LIMIT 1`).Scan(&auditChunks, &auditMemories); err != nil {
		t.Fatal(err)
	}
	if auditChunks != "0" || auditMemories != "1" {
		t.Fatalf("the audit detail names chunks=%s memories=%s, want 0 and 1", auditChunks, auditMemories)
	}
	if _, err := e.store.BackfillEmbeddings(ctx, 100); err != nil {
		t.Fatal(err)
	}
	_, bad2 := r.calls()
	if bad2 == bad {
		t.Fatal("clearing the errors did not make the refused memory text eligible again")
	}
	bad = bad2
	// a new model: it is tried again (and refused again, now for the new model)
	r.model = "another-model"
	if _, err := e.store.BackfillEmbeddings(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, after := r.calls(); after == bad {
		t.Fatal("a model change did not make the refused text eligible again")
	}
	if s := readRefusalState(t, conn); s.badErrorModel != "another-model" {
		t.Fatalf("%+v", s)
	}
}

// a memory text longer than the bound on index texts is cut before it is sent (as a chunk's is, D49): the server sees at most that much.
func TestALongMemoryTextIsCutBeforeItIsEmbedded(t *testing.T) {
	for _, pass := range []string{"projection", "backfill"} {
		t.Run(pass, func(t *testing.T) { aLongMemoryTextIsCut(t, pass) })
	}
}

func aLongMemoryTextIsCut(t *testing.T, pass string) {
	e := newEnv(t)
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
	e.store.Embedder = nil
	long := strings.Repeat("记", 4000) // 12000 bytes
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:8000", "subject", "carol", long, "internal", e.now))
	e.store.MaxMemoryTokens = 8192 // so that the byte bound, not the rune budget, is what cuts here
	m := &maxLenEmbedder{inner: e.embedder}
	e.store.Embedder = m
	var err error
	if pass == "projection" {
		_, err = e.store.Project(context.Background(), 100)
	} else {
		_, err = e.store.BackfillEmbeddings(context.Background(), 100)
	}
	if err != nil {
		t.Fatal(err)
	}
	if m.longest == 0 || m.longest > 8192 {
		t.Fatalf("the longest text sent was %d bytes", m.longest)
	}
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var n int
	_ = conn.QueryRow(context.Background(), `SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d records have a vector", n)
	}
}

type maxLenEmbedder struct {
	inner   embedding.Embedder
	longest int
}

func (m *maxLenEmbedder) Model() string { return m.inner.Model() }
func (m *maxLenEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, t := range texts {
		m.longest = max(m.longest, len(t))
	}
	return m.inner.Embed(ctx, texts)
}

func TestEmbeddingRequestsAreSplitIntoBatchesOfAtMost64(t *testing.T) {
	e := newEnv(t)
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
	e.store.Embedder = nil
	for i := 0; i < 200; i++ {
		e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", fmt.Sprintf("order:%d", 9000+i), "subject", "carol", fmt.Sprintf("record number %d about shipment %d", i, i*7), "internal", e.now.Add(time.Duration(i)*time.Second)))
	}
	r := &refusingEmbedder{inner: e.embedder}
	e.store.Embedder = r
	n, err := e.store.Project(context.Background(), 500)
	if err != nil || n != 200 {
		t.Fatalf("%d %v", n, err)
	}
	sizes, _ := r.calls()
	if fmt.Sprint(sizes) != "[64 64 64 8]" {
		t.Fatalf("request sizes %v, want [64 64 64 8] with no per-text fallback", sizes)
	}
	// the backfill splits the same way: forget the vectors and run it
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), `UPDATE memory_records SET embedding = NULL, embedding_model = NULL`); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.sizes = nil
	r.mu.Unlock()
	if n, err := e.store.BackfillEmbeddings(context.Background(), 200); err != nil || n != 200 {
		t.Fatalf("%d %v", n, err)
	}
	if sizes, _ := r.calls(); fmt.Sprint(sizes) != "[64 64 64 8]" {
		t.Fatalf("backfill request sizes %v", sizes)
	}
}

// the write path (a document of more than 64 chunks, embedded as it is written) is split as well: the server would refuse the whole
// batch, and the document would be left for the backfill. This is a regression guard: the write path already split into batches of 64
// before D83, so it is not red against the old code (no removal row for it other than R667).
func TestADocumentOfManyChunksIsEmbeddedAtWriteInBatchesOfAtMost64(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	r := &refusingEmbedder{inner: e.embedder}
	e.store.Embedder = r
	var sb strings.Builder
	for i := 0; i < 70; i++ {
		fmt.Fprintf(&sb, "# Section %d\n\nparagraph about subject %d.\n\n", i, i)
	}
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://many", "", sb.String()))
	if d["chunkCount"].(float64) < 65 {
		t.Fatalf("only %v chunks", d["chunkCount"])
	}
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var without int
	_ = conn.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE embedding IS NULL) FROM knowledge_chunks`).Scan(&without)
	sizes, _ := r.calls()
	if without != 0 {
		t.Fatalf("%d chunks were left without a vector (request sizes %v)", without, sizes)
	}
	for _, n := range sizes {
		if n > 64 {
			t.Fatalf("request sizes %v", sizes)
		}
	}
}

// tokenLimitEmbedder refuses (413) any single text of more than 2048 "tokens", one per CJK rune and one per ASCII word, as the
// documents instance does for Chinese; it records the longest text it was sent, in runes.
type tokenLimitEmbedder struct {
	inner   embedding.Embedder
	longest int
	refused int
}

func (m *tokenLimitEmbedder) Model() string { return m.inner.Model() }
func (m *tokenLimitEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, t := range texts {
		tokens := len(strings.Fields(t))
		for _, r := range t {
			if r >= 0x4e00 && r <= 0x9fff {
				tokens++
			}
		}
		m.longest = max(m.longest, len([]rune(t)))
		if tokens > 2048 {
			m.refused++
			return nil, &embedding.StatusError{Status: 413}
		}
	}
	return m.inner.Embed(ctx, texts)
}

func TestALongChineseMemoryTextIsCutToTheRuneBudgetAndNotRefused(t *testing.T) {
	for _, pass := range []string{"projection", "backfill"} {
		t.Run(pass, func(t *testing.T) {
			e := newEnv(t)
			e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
			e.store.Embedder = nil
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:8100", "subject", "carol", strings.Repeat("记", 3000), "internal", e.now))
			m := &tokenLimitEmbedder{inner: e.embedder}
			e.store.Embedder = m
			var err error
			if pass == "projection" {
				_, err = e.store.Project(context.Background(), 100)
			} else {
				_, err = e.store.BackfillEmbeddings(context.Background(), 100)
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.refused != 0 || m.longest == 0 || m.longest > 1800 {
				t.Fatalf("refused %d times, longest text %d runes (want at most 1800)", m.refused, m.longest)
			}
			conn, err := pgx.Connect(context.Background(), e.ownerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(context.Background())
			var withVector, withError int
			_ = conn.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE embedding IS NOT NULL), count(*) FILTER (WHERE embed_error IS NOT NULL) FROM memory_records`).Scan(&withVector, &withError)
			if withVector != 1 || withError != 0 {
				t.Fatalf("%d with a vector, %d with an error", withVector, withError)
			}
		})
	}
}
