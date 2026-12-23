package integration

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"idp-cmi/internal/embedding"
)

// D80: no database transaction is held across an embedder call.

// gateEmbedder blocks every call until released and says when one has started; during runs inside the call; err fails it.
type gateEmbedder struct {
	inner   embedding.Embedder
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int64
	during  func()
	err     error
	once    sync.Once
}

func newGate(inner embedding.Embedder) *gateEmbedder {
	return &gateEmbedder{inner: inner, entered: make(chan struct{}, 64), release: make(chan struct{})}
}
func (g *gateEmbedder) Model() string { return g.inner.Model() }
func (g *gateEmbedder) open()         { g.once.Do(func() { close(g.release) }) }
func (g *gateEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	g.calls.Add(1)
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if g.during != nil {
		g.during()
	}
	if g.err != nil {
		return nil, g.err
	}
	return g.inner.Embed(ctx, texts)
}

func (g *gateEmbedder) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(15 * time.Second):
		t.Fatal("the embedder was never called")
	}
}

type projResult struct {
	n   int
	err error
}

func startProject(e *env, g *gateEmbedder) chan projResult {
	e.store.Embedder = g
	out := make(chan projResult, 1)
	go func() {
		n, err := e.store.Project(context.Background(), 200)
		out <- projResult{n, err}
	}()
	return out
}

func finish(t *testing.T, g *gateEmbedder, out chan projResult) projResult {
	t.Helper()
	g.open()
	select {
	case r := <-out:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the pass did not finish")
	}
	return projResult{}
}

// erase requests an erasure and fails if it does not return within 3 s (it must not wait for the embedder).
func eraseQuickly(t *testing.T, e *env, g *gateEmbedder, body map[string]any) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		er := e.must(201, "POST", "/api/v1/erasures", "eli", body, "Idempotency-Key", key())
		st, _ := e.call("POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "eva", nil)
		if st != 200 {
			t.Errorf("erasure: %d", st)
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("the erasure request waited for the embedder")
		g.open()
		<-done
	}
}

func TestErasureDoesNotWaitForAProjectionThatIsEmbedding(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	a := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://a", "", longText("claima", 12)))["documentId"].(string)
	b := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://b", "", longText("claimb", 12)))["documentId"].(string)
	m := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "claimm", "tenant", "", "claimm record under erasure", "internal", e.now))["recordId"].(string)
	if _, err := conn.Exec(ctx, `UPDATE knowledge_chunks SET embedding = NULL, embedding_model = NULL WHERE document_id = ANY($1::uuid[])`, []string{a, b}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE memory_records SET embedding = NULL, embedding_model = NULL WHERE id = $1`, m); err != nil {
		t.Fatal(err)
	}
	g := newGate(e.embedder)
	out := startProject(e, g)
	g.waitEntered(t)
	eraseQuickly(t, e, g, map[string]any{"documentIds": []string{a}, "recordIds": []string{m}, "reason": "while embedding"})
	if r := finish(t, g, out); r.err != nil {
		t.Fatal(r.err)
	}
	var vecA, vecB int
	if err := conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE document_id = $1 AND embedding IS NOT NULL), count(*) FILTER (WHERE document_id = $2 AND embedding IS NOT NULL) FROM knowledge_chunks`, a, b).Scan(&vecA, &vecB); err != nil {
		t.Fatal(err)
	}
	if vecA != 0 || vecB == 0 {
		t.Fatalf("vectors: erased document %d (want 0), the other %d (want some)", vecA, vecB)
	}
	var memVec int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM memory_records WHERE id = $1 AND embedding IS NOT NULL`, m).Scan(&memVec); err != nil || memVec != 0 {
		t.Fatalf("the erased record got a vector %v", err)
	}
	if open, retired, other := eventState(t, conn, a, m); open != 0 || retired == 0 || other != 0 {
		t.Fatalf("the erased objects' events: %d open, %d retired, %d processed otherwise", open, retired, other)
	}
	var touched int // the worker's write leaves a retired event alone
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM projection_events WHERE object_id = ANY($1::uuid[]) AND attempts <> 0`, []string{a, m}).Scan(&touched); err != nil || touched != 0 {
		t.Fatalf("%d retired events were written over by the worker %v", touched, err)
	}
	if open, _, other := eventState(t, conn, b); open != 0 || other == 0 {
		t.Fatalf("the other document's events: %d open, %d processed by the worker", open, other)
	}
}

func TestErasureDoesNotWaitForABackfillThatIsEmbedding(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	c := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://c", "", longText("backfillc", 12)))["documentId"].(string)
	if _, err := conn.Exec(ctx, `UPDATE knowledge_chunks SET embedding = NULL, embedding_model = NULL WHERE document_id = $1`, c); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE projection_events SET processed_at = now()`); err != nil {
		t.Fatal(err)
	}
	g := newGate(e.embedder)
	e.store.Embedder = g
	out := make(chan projResult, 1)
	go func() {
		n, err := e.store.BackfillEmbeddings(ctx, 100)
		out <- projResult{n, err}
	}()
	g.waitEntered(t)
	eraseQuickly(t, e, g, map[string]any{"documentIds": []string{c}, "reason": "while backfilling"})
	if r := finish(t, g, out); r.err != nil {
		t.Fatal(r.err)
	}
	var vec int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM knowledge_chunks WHERE document_id = $1 AND embedding IS NOT NULL`, c).Scan(&vec); err != nil || vec != 0 {
		t.Fatalf("the erased document got %d vectors from the backfill %v", vec, err)
	}
}

func TestASecondPassDoesNotTakeClaimedEvents(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	e.store.Embedder = nil // written without a vector: the projection has it to make (D102)
	e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://p", "", longText("claimp", 6)))
	g := newGate(e.embedder)
	out := startProject(e, g)
	g.waitEntered(t)
	before := g.calls.Load()
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if n, err := e.store.Project(cctx, 200); err != nil || n != 0 || g.calls.Load() != before {
		t.Fatalf("the second pass took %d claimed events (%d new embedder calls) %v", n, g.calls.Load()-before, err)
	}
	if r := finish(t, g, out); r.err != nil || r.n == 0 {
		t.Fatalf("first pass %+v", r)
	}
}

func TestAnExpiredClaimIsTakenAgainAndProcessedOnce(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	e.store.Embedder = nil // written without a vector: the projection has it to make (D102)
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://x", "", "expiring claim text"))["documentId"].(string)
	e.store.Embedder = e.embedder
	// a worker took the event and died: its lease is still running, then it has run out
	if _, err := conn.Exec(ctx, `UPDATE projection_events SET claim_token = 'dead', claimed_until = now() + interval '1 hour' WHERE object_id = $1`, d); err != nil {
		t.Fatal(err)
	}
	if n, err := e.store.Project(ctx, 200); err != nil || n != 0 {
		t.Fatalf("an event under a live claim was taken: %d %v", n, err)
	}
	if _, err := conn.Exec(ctx, `UPDATE projection_events SET claimed_until = now() - interval '1 minute' WHERE object_id = $1`, d); err != nil {
		t.Fatal(err)
	}
	n, err := e.store.Project(ctx, 200)
	if err != nil || n != 1 {
		t.Fatalf("the expired claim: %d %v", n, err)
	}
	if n, _ := e.store.Project(ctx, 200); n != 0 {
		t.Fatalf("processed twice: %d", n)
	}
	var attempts int
	var tok string
	if err := conn.QueryRow(ctx, `SELECT attempts, claim_token FROM projection_events WHERE object_id = $1 AND processed_at IS NOT NULL`, d).Scan(&attempts, &tok); err != nil || attempts != 1 || tok == "dead" {
		t.Fatalf("attempts %d token %q %v", attempts, tok, err)
	}
}

func TestAnEmbedFailureReleasesTheClaimAndCountsTheAttempt(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	e.store.Embedder = nil // written without a vector: the projection has it to make (D102)
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://f", "", "failing embed text"))["documentId"].(string)
	g := newGate(e.embedder)
	g.err = errors.New("endpoint down")
	g.open()
	e.store.Embedder = g
	if n, err := e.store.Project(ctx, 200); err == nil || n != 0 {
		t.Fatalf("project %d %v", n, err)
	}
	var attempts int
	var until *time.Time
	var tok *string
	var processed bool
	if err := conn.QueryRow(ctx, `SELECT attempts, claimed_until, claim_token, processed_at IS NOT NULL FROM projection_events WHERE object_id = $1`, d).Scan(&attempts, &until, &tok, &processed); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || until != nil || tok != nil || processed {
		t.Fatalf("attempts %d claimed_until %v token %v processed %v", attempts, until, tok, processed)
	}
	g.err = nil // the endpoint is back: the event is taken at once, not after a lease
	if n, err := e.store.Project(ctx, 200); err != nil || n != 1 {
		t.Fatalf("after the release: %d %v", n, err)
	}
}

func TestTextReplacedBetweenClaimAndWriteGetsNoStaleVector(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://r", "", "oldtext before the re-conversion"))["documentId"].(string)
	if _, err := conn.Exec(ctx, `UPDATE knowledge_chunks SET embedding = NULL, embedding_model = NULL WHERE document_id = $1`, d); err != nil {
		t.Fatal(err)
	}
	g := newGate(e.embedder)
	g.during = func() { // a re-conversion commits in place: new text, no vector yet
		if _, err := conn.Exec(ctx, `UPDATE knowledge_chunks SET index_text = 'newtext after', content = 'newtext after' WHERE document_id = $1`, d); err != nil {
			t.Error(err)
		}
	}
	out := startProject(e, g)
	g.waitEntered(t)
	if r := finish(t, g, out); r.err != nil {
		t.Fatal(r.err)
	}
	var vec int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM knowledge_chunks WHERE document_id = $1 AND embedding IS NOT NULL`, d).Scan(&vec); err != nil || vec != 0 {
		t.Fatalf("a vector of the old text was written to the new text %v", err)
	}
}

func TestNoTransactionIsHeldWhileTheEmbedderWorks(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	e.store.Embedder = nil // written without a vector: the projection has it to make (D102)
	e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://i", "", longText("idle", 6)))
	e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "idle", "tenant", "", "idle memory record", "internal", e.now))
	idle := func() (n int) {
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename = 'idp_cmi_it_svc' AND state LIKE 'idle in transaction%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	g := newGate(e.embedder)
	out := startProject(e, g)
	g.waitEntered(t)
	if n := idle(); n != 0 {
		t.Errorf("the projection holds %d open transactions while it embeds", n)
	}
	finish(t, g, out)
	// the same for the backfill
	if _, err := conn.Exec(ctx, `UPDATE knowledge_chunks SET embedding = NULL, embedding_model = NULL; UPDATE memory_records SET embedding = NULL, embedding_model = NULL`); err != nil {
		t.Fatal(err)
	}
	g2 := newGate(e.embedder)
	e.store.Embedder = g2
	bout := make(chan projResult, 1)
	go func() { n, err := e.store.BackfillEmbeddings(ctx, 100); bout <- projResult{n, err} }()
	g2.waitEntered(t)
	if n := idle(); n != 0 {
		t.Errorf("the backfill holds %d open transactions while it embeds", n)
	}
	g2.open()
	if r := <-bout; r.err != nil || r.n == 0 {
		t.Fatal(fmt.Sprint(r))
	}
}

func TestAWorkerThatLostItsClaimDoesNotMarkTheEvent(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	ctx := context.Background()
	conn := retireOwner(e, t)
	e.store.Embedder = nil // written without a vector: the projection has it to make (D102)
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://lost", "", "lost claim text"))["documentId"].(string)
	g := newGate(e.embedder)
	g.during = func() { // the lease ran out and another worker has the event now
		if _, err := conn.Exec(ctx, `UPDATE projection_events SET claim_token = 'theirs', claimed_until = now() + interval '1 hour' WHERE object_id = $1`, d); err != nil {
			t.Error(err)
		}
	}
	out := startProject(e, g)
	g.waitEntered(t)
	if r := finish(t, g, out); r.err != nil {
		t.Fatal(r.err)
	}
	if open, _, _ := eventState(t, conn, d); open != 1 {
		t.Fatalf("the worker that lost its claim marked the event processed (%d open)", open)
	}
}
