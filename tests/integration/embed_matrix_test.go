package integration

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/embedding"
)

// D91: the error matrix. One rule tells an endpoint fault from a text's own fault: the probe text, never a member's text. Every
// row is run for the projection and for the backfill, with memory texts only, chunks only, and both mixed.

// matrixEmbedder scripts the endpoint: calls that hold the bad text answer badStatus (any size, so a batch with it fails and the text
// alone fails); after okRequests requests every call answers allStatus (a quota that runs out, an outage that starts); allStatus from
// the start when okRequests is 0 and allStatus is set. It records the size of every call.
type matrixEmbedder struct {
	inner      embedding.Embedder
	badStatus  int
	allStatus  int
	okRequests int // -1: allStatus applies from the first request
	// exceptProbe: allStatus does not apply to the probe text (the endpoint answers, every text of a member fails)
	exceptProbe bool
	// batchStatus answers every call of more than one text; rate and rng: that share of the calls (seeded: the residual chance that a healthy text is refused twice in a row is rate squared, 2.25% at 15%; the seed is one where it does not happen) answers 400
	batchStatus int
	rate        float64
	rng         *rand.Rand
	injected    int // how many random 400s were answered
	mu          sync.Mutex
	sizes       []int
	left        int
}

func newMatrixEmbedder(inner embedding.Embedder) *matrixEmbedder {
	return &matrixEmbedder{inner: inner, okRequests: -1}
}

func (m *matrixEmbedder) Model() string { return m.inner.Model() }
func (m *matrixEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	m.mu.Lock()
	m.sizes = append(m.sizes, len(texts))
	allStatus, badStatus := m.allStatus, m.badStatus
	failAll := false
	if m.exceptProbe && len(texts) == 1 && texts[0] == embedding.ProbeText {
		allStatus = 0
	}
	random := m.rate > 0 && m.rng.Float64() < m.rate
	if allStatus != 0 {
		if m.okRequests < 0 {
			failAll = true
		} else if m.left < m.okRequests {
			m.left++
		} else {
			failAll = true
		}
	}
	m.mu.Unlock()
	if failAll {
		return nil, &embedding.StatusError{Status: allStatus}
	}
	if random {
		m.mu.Lock()
		m.injected++
		m.mu.Unlock()
		return nil, &embedding.StatusError{Status: 400}
	}
	if m.batchStatus != 0 && len(texts) > 1 {
		return nil, &embedding.StatusError{Status: m.batchStatus}
	}
	if badStatus != 0 {
		for _, t := range texts {
			if strings.Contains(t, badMemory) {
				return nil, &embedding.StatusError{Status: badStatus}
			}
		}
	}
	return m.inner.Embed(ctx, texts)
}
func (m *matrixEmbedder) calls() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.sizes) }
func (m *matrixEmbedder) fix() {
	m.mu.Lock()
	m.allStatus, m.badStatus, m.batchStatus, m.rate = 0, 0, 0, 0
	m.mu.Unlock()
}

// seedMatrix writes total texts with no embedder: memory records, chunks of one document, or the first half memory and the rest chunks.
// The text at index bad (-1: none) holds the marker. It returns how many texts there are.
func seedMatrix(t *testing.T, e *env, kind string, total, bad int) {
	t.Helper()
	nMem := map[string]int{"memory": total, "chunks": 0, "mixed": total / 2}[kind]
	e.store.Embedder = nil
	for k := 0; k < nMem; k++ {
		text := fmt.Sprintf("record number %d about shipment %d", k, k*7)
		if k == bad {
			text = badMemory + " " + text
		}
		e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", fmt.Sprintf("order:%d", 40000+k), "subject", "carol", text, "internal", e.now.Add(time.Duration(k)*time.Second)))
	}
	if nMem < total {
		var sb strings.Builder
		for k := nMem; k < total; k++ {
			marker := ""
			if k == bad {
				marker = badMemory + " "
			}
			fmt.Fprintf(&sb, "# Section %d\n\n%sparagraph about subject %d.\n\n", k, marker, k)
		}
		e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://matrix", "", sb.String()))
	}
}

func matrixCounts(t *testing.T, conn *pgx.Conn) (vectors, total, recorded int) {
	t.Helper()
	vectors = count(t, conn, `SELECT (SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL) + (SELECT count(*) FROM knowledge_chunks WHERE embedding IS NOT NULL)`)
	total = count(t, conn, `SELECT (SELECT count(*) FROM memory_records) + (SELECT count(*) FROM knowledge_chunks)`)
	recorded = count(t, conn, `SELECT (SELECT count(*) FROM memory_records WHERE embed_error IS NOT NULL OR embed_attempts <> 0 OR embed_retry_at IS NOT NULL) + (SELECT count(*) FROM knowledge_chunks WHERE embed_error IS NOT NULL OR embed_attempts <> 0 OR embed_retry_at IS NOT NULL)`)
	return
}

// badState reads what is recorded for the text with the marker, in whichever table it is
func badState(t *testing.T, conn *pgx.Conn) (permanent bool, attempts int, retry bool, vector bool) {
	t.Helper()
	q := `SELECT embed_error IS NOT NULL, embed_attempts, embed_retry_at IS NOT NULL, embedding IS NOT NULL FROM %s WHERE %s LIKE '%%` + badMemory + `%%'`
	err := conn.QueryRow(context.Background(), fmt.Sprintf(q, "memory_records", "content")).Scan(&permanent, &attempts, &retry, &vector)
	if err == pgx.ErrNoRows {
		err = conn.QueryRow(context.Background(), fmt.Sprintf(q, "knowledge_chunks", "index_text")).Scan(&permanent, &attempts, &retry, &vector)
	}
	if err != nil {
		t.Fatal(err)
	}
	return
}

func runPass(e *env, pass string) error {
	var err error
	if pass == "projection" {
		_, err = e.store.Project(context.Background(), 200)
	} else {
		_, err = e.store.BackfillEmbeddings(context.Background(), 200)
	}
	return err
}

type matrixRow struct {
	name  string
	total int
	bad   func(total int) int // the index of the bad text, -1 for none
	setup func(m *matrixEmbedder)
	// fixAll: after the check the endpoint is fixed (the bad text too) and the next pass must embed everything; afterFix runs first
	fixAll   bool
	afterFix func(t *testing.T, e *env, conn *pgx.Conn, pass string)
	check    func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total int, bad int, err error, pass string)
}

func batches(total int) int { return (total + 63) / 64 }

func TestTheErrorMatrix(t *testing.T) {
	none := func(int) int { return -1 }
	positions := map[string]func(int) int{"first": func(int) int { return 0 }, "middle": func(n int) int { return n / 2 }, "last": func(n int) int { return n - 1 }}
	var rows []matrixRow
	rows = append(rows,
		matrixRow{name: "all OK", total: 130, bad: none, setup: func(m *matrixEmbedder) {},
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err != nil {
					t.Fatal(err)
				}
				if v, n, r := matrixCounts(t, conn); v != n || r != 0 {
					t.Fatalf("%d of %d have a vector, %d recorded", v, n, r)
				}
				if m.calls() != batches(total) {
					t.Fatalf("%d calls (%v), want %d: one per batch", m.calls(), m.sizes, batches(total))
				}
			}},
		matrixRow{name: "503 everywhere", total: 130, bad: none, setup: func(m *matrixEmbedder) { m.allStatus = 503 },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error from a dead endpoint")
				}
				if v, _, r := matrixCounts(t, conn); v != 0 || r != 0 {
					t.Fatalf("%d vectors, %d recorded: nothing may be recorded", v, r)
				}
				if m.calls() != 2 {
					t.Fatalf("%d calls (%v), want 2: the batch and the probe", m.calls(), m.sizes)
				}
			}},
		matrixRow{name: "400 everywhere", total: 130, bad: none, setup: func(m *matrixEmbedder) { m.allStatus = 400 },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error from an endpoint that answers 400 to everything")
				}
				if v, _, r := matrixCounts(t, conn); v != 0 || r != 0 {
					t.Fatalf("%d vectors, %d recorded: nothing may be recorded", v, r)
				}
				if m.calls() > 5 {
					t.Fatalf("%d calls (%v), want at most 5: the batch, three single texts, the probe", m.calls(), m.sizes)
				}
			}},
		matrixRow{name: "quota: OK for one request, then 400", total: 130, bad: none, setup: func(m *matrixEmbedder) { m.allStatus, m.okRequests = 400, 1 },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error")
				}
				if v, _, r := matrixCounts(t, conn); v != 64 || r != 0 {
					t.Fatalf("%d vectors (want the first batch's 64), %d recorded (want 0)", v, r)
				}
				if m.calls() > 6 { // batch 1 ok, batch 2 refused, three single texts, the probe
					t.Fatalf("%d calls (%v), want at most 6", m.calls(), m.sizes)
				}
			}},
		matrixRow{name: "outage: OK for one request, then 503", total: 130, bad: none, setup: func(m *matrixEmbedder) { m.allStatus, m.okRequests = 503, 1 },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error")
				}
				if v, _, r := matrixCounts(t, conn); v != 64 || r != 0 {
					t.Fatalf("%d vectors (want the first batch's 64), %d recorded (want 0)", v, r)
				}
				if m.calls() > 3 { // batch 1 ok, batch 2 refused, the probe
					t.Fatalf("%d calls (%v), want at most 3", m.calls(), m.sizes)
				}
			}},
	)
	quotaLast := func(k int) matrixRow { // 130 texts, the first holds a text that makes its batch go text by text; the quota ends on the last k single texts of that batch
		return matrixRow{name: fmt.Sprintf("quota ends on the last %d texts of a batch going text by text", k), total: 130, bad: func(int) int { return 0 }, fixAll: true,
			setup: func(m *matrixEmbedder) { m.badStatus, m.allStatus, m.okRequests = 413, 400, 1+64-k }, // the batch, then 64 single texts
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error")
				}
				if v, _, r := matrixCounts(t, conn); v != 63-k || r != 0 {
					t.Fatalf("%d vectors (want %d: the first batch's texts before the quota ended), %d recorded (want 0: the last texts are undecided)", v, 63-k, r)
				}
				if m.calls() > 1+64+1 { // the batch, 64 single texts, the probe before recording
					t.Fatalf("%d calls (%v)", m.calls(), m.sizes)
				}
			}}
	}
	rows = append(rows, quotaLast(1), quotaLast(2),
		matrixRow{name: "15% random 400s and one bad text", total: 11, bad: func(int) int { return 5 },
			setup: func(m *matrixEmbedder) { m.badStatus, m.rate, m.rng = 400, 0.15, rand.New(rand.NewSource(2)) },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				for round := 0; round < 5; round++ { // the first pass was run by the caller; a pass may stop on a random failure of the probe
					if _, _, _, vec := badState(t, conn); round > 0 && vec {
						t.Fatal("the bad text has a vector")
					}
					_ = runPass(e, pass)
				}
				if m.injected < 2 {
					t.Fatalf("only %d random 400s were injected: the row proves nothing", m.injected)
				}
				healthy := count(t, conn, `SELECT (SELECT count(*) FROM memory_records WHERE embed_error IS NOT NULL AND content NOT LIKE '%`+badMemory+`%') + (SELECT count(*) FROM knowledge_chunks WHERE embed_error IS NOT NULL AND index_text NOT LIKE '%`+badMemory+`%')`)
				if healthy != 0 {
					t.Fatalf("%d healthy texts were recorded as permanently failed after 6 rounds of an endpoint that answers 400 at random", healthy)
				}
				if perm, _, _, _ := badState(t, conn); !perm {
					t.Fatal("the bad text was not recorded as permanent")
				}
			}},
		matrixRow{name: "probe OK, every member text 503", total: 200, bad: none, fixAll: true,
			setup: func(m *matrixEmbedder) { m.allStatus, m.exceptProbe = 503, true },
			afterFix: func(t *testing.T, e *env, conn *pgx.Conn, pass string) {
				for _, q := range []string{`UPDATE memory_records SET embed_retry_at = NULL`, `UPDATE knowledge_chunks SET embed_retry_at = NULL`} {
					if _, err := conn.Exec(context.Background(), q); err != nil {
						t.Fatal(err)
					}
				}
				if pass == "projection" { // its events of the first batch are done: the backfill is what retries them
					if _, err := e.store.BackfillEmbeddings(context.Background(), 200); err != nil {
						t.Fatal(err)
					}
				}
			},
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error")
				}
				perm := count(t, conn, `SELECT (SELECT count(*) FROM memory_records WHERE embed_error IS NOT NULL) + (SELECT count(*) FROM knowledge_chunks WHERE embed_error IS NOT NULL)`)
				if v, _, _ := matrixCounts(t, conn); v != 0 || perm != 0 {
					t.Fatalf("%d vectors, %d permanent", v, perm)
				}
				if m.calls() > 8 {
					t.Fatalf("%d calls (%v), want at most 8", m.calls(), m.sizes)
				}
			}},
		matrixRow{name: "429 on batches", total: 130, bad: none, setup: func(m *matrixEmbedder) { m.batchStatus = 429 },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error")
				}
				if v, _, r := matrixCounts(t, conn); v != 0 || r != 0 {
					t.Fatalf("%d vectors, %d recorded", v, r)
				}
				if m.calls() > 2 {
					t.Fatalf("%d calls (%v), want at most 2", m.calls(), m.sizes)
				}
			}},
		matrixRow{name: "429 on everything", total: 130, bad: none, setup: func(m *matrixEmbedder) { m.allStatus = 429 },
			check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
				if err == nil {
					t.Fatal("no error")
				}
				if v, _, r := matrixCounts(t, conn); v != 0 || r != 0 {
					t.Fatalf("%d vectors, %d recorded", v, r)
				}
				if m.calls() > 2 {
					t.Fatalf("%d calls (%v), want at most 2", m.calls(), m.sizes)
				}
			}},
	)
	for pos, at := range positions {
		for _, others := range []int{10, 129} {
			pos, at, others := pos, at, others
			rows = append(rows,
				matrixRow{name: fmt.Sprintf("one text always 500, %s of %d", pos, others+1), total: others + 1, bad: at, setup: func(m *matrixEmbedder) { m.badStatus = 500 },
					check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
						if err != nil {
							t.Fatal(err)
						}
						if v, n, _ := matrixCounts(t, conn); v != n-1 {
							t.Fatalf("%d of %d have a vector, want all but the bad one", v, n)
						}
						if perm, attempts, retry, vec := badState(t, conn); perm || attempts < 1 || !retry || vec {
							t.Fatalf("the bad text: permanent=%v attempts=%d retry=%v vector=%v, want transient attempts and a retry time", perm, attempts, retry, vec)
						}
						if bound := batches(total) + 1 + 64 + 1; m.calls() > bound { // the batch, the probe, 64 single texts, and a probe at the end when the bad text was the last
							t.Fatalf("%d calls (%v), want at most %d", m.calls(), m.sizes, bound)
						}
					}},
				matrixRow{name: fmt.Sprintf("one text always 413, %s of %d", pos, others+1), total: others + 1, bad: at, setup: func(m *matrixEmbedder) { m.badStatus = 413 },
					check: func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total, bad int, err error, pass string) {
						if err != nil {
							t.Fatal(err)
						}
						if v, n, _ := matrixCounts(t, conn); v != n-1 {
							t.Fatalf("%d of %d have a vector, want all but the bad one", v, n)
						}
						if perm, attempts, _, vec := badState(t, conn); !perm || attempts > 1 || vec { // a memory record counts the attempt, a chunk does not (D58)
							t.Fatalf("the bad text: permanent=%v attempts=%d vector=%v, want permanent after at most one attempt", perm, attempts, vec)
						}
						if bound := batches(total) + 64 + 3; m.calls() > bound { // 64 single texts, the second attempt, a probe before it when the bad text was the last, and one after it
							t.Fatalf("%d calls (%v), want at most %d", m.calls(), m.sizes, bound)
						}
					}},
			)
		}
	}
	slots := make(chan struct{}, 4)
	for _, kind := range []string{"memory", "chunks", "mixed"} {
		for _, pass := range []string{"projection", "backfill"} {
			for _, row := range rows {
				kind, pass, row := kind, pass, row
				t.Run(kind+"/"+pass+"/"+row.name, func(t *testing.T) {
					t.Parallel() // a row has a database, a store and an endpoint of its own; four at a time, for the server's connections
					slots <- struct{}{}
					defer func() { <-slots }()
					e := newEnv(t)
					kbSources(e)
					ordersSource(e)
					bad := row.bad(row.total)
					seedMatrix(t, e, kind, row.total, bad)
					m := newMatrixEmbedder(e.embedder)
					row.setup(m)
					e.store.Embedder = m
					conn := ownerConn(t, e)
					_, n, _ := matrixCounts(t, conn)
					if n < row.total-1 || n > row.total+1 {
						t.Fatalf("%d texts were written, wanted %d", n, row.total)
					}
					err := runPass(e, pass)
					row.check(t, e, conn, m, n, bad, err, pass)
					t.Logf("MATRIX calls=%d sizes=%v", m.calls(), m.sizes)
					// the endpoint fixed: the next pass embeds everything that is not embedded yet (a text in its backoff or refused for good excepted)
					if bad < 0 || row.fixAll {
						m.fix()
						if row.afterFix != nil {
							row.afterFix(t, e, conn, pass)
						}
						if err := runPass(e, pass); err != nil {
							t.Fatalf("after the fix: %v", err)
						}
						if v, n, r := matrixCounts(t, conn); v != n || r != 0 {
							t.Fatalf("after the fix %d of %d have a vector, %d recorded", v, n, r)
						}
					}
				})
			}
		}
	}
}

// fewer than three texts fail in a row, so only the probe before recording tells a failing endpoint from refused texts (D91, D)
func TestAnAll400EndpointWithTwoTextsRecordsNothing(t *testing.T) {
	for _, pass := range []string{"projection", "backfill"} {
		t.Run(pass, func(t *testing.T) {
			e := newEnv(t)
			ordersSource(e)
			seedMatrix(t, e, "memory", 2, -1)
			m := newMatrixEmbedder(e.embedder)
			m.allStatus = 400
			e.store.Embedder = m
			conn := ownerConn(t, e)
			if err := runPass(e, pass); err == nil {
				t.Fatal("no error")
			}
			if v, _, r := matrixCounts(t, conn); v != 0 || r != 0 {
				t.Fatalf("%d vectors, %d recorded", v, r)
			}
			m.fix()
			if err := runPass(e, pass); err != nil {
				t.Fatal(err)
			}
			if v, n, r := matrixCounts(t, conn); v != n || r != 0 {
				t.Fatalf("after the fix %d of %d, %d recorded", v, n, r)
			}
		})
	}
}

// D92: a 429 with a Retry-After holds the workers off until it has passed: no request is made by the next pass
func TestARateLimitWithRetryAfterHoldsTheNextPass(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	seedMatrix(t, e, "memory", 5, -1)
	em := &statusEmbedderAll{inner: e.embedder, status: 429}
	e.store.Embedder = &retryAfterEmbedder{statusEmbedderAll: em, after: time.Hour}
	if _, err := e.store.Project(context.Background(), 100); err == nil {
		t.Fatal("no error")
	}
	if n := em.calls(); n != 1 {
		t.Fatalf("%d calls to a rate-limited endpoint", n)
	}
	if _, err := e.store.BackfillEmbeddings(context.Background(), 100); err != nil || em.calls() != 1 {
		t.Fatalf("the backfill ran inside the Retry-After: calls=%d err=%v", em.calls(), err)
	}
	if _, err := e.store.Project(context.Background(), 100); err != nil || em.calls() != 1 {
		t.Fatalf("the projection ran inside the Retry-After: calls=%d err=%v", em.calls(), err)
	}
}

type retryAfterEmbedder struct {
	*statusEmbedderAll
	after time.Duration
}

func (r *retryAfterEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	_, _ = r.statusEmbedderAll.Embed(ctx, texts) // for the call record
	return nil, &embedding.StatusError{Status: 429, RetryAfter: r.after}
}

// D92: a probe the endpoint refuses is counted, so that a probe text refused by the configuration can raise an alarm
func TestAFailedProbeIsCounted(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	seedMatrix(t, e, "memory", 5, -1)
	m := newMatrixEmbedder(e.embedder)
	m.allStatus = 503
	e.store.Embedder = m
	if err := runPass(e, "projection"); err == nil {
		t.Fatal("no error")
	}
	if got := metricsText(e); !strings.Contains(got, `idp_cmi_embed_probe_failures_total{role="documents"} 1`) {
		t.Fatalf("no probe failure counted:\n%s", got)
	}
}
