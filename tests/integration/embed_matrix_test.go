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
	mu         sync.Mutex
	sizes      []int
	left       int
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
	m.allStatus, m.badStatus = 0, 0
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
	check func(t *testing.T, e *env, conn *pgx.Conn, m *matrixEmbedder, total int, bad int, err error, pass string)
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
						if bound := batches(total) + 1 + 64; m.calls() > bound {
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
						if bound := batches(total) + 64 + 1; m.calls() > bound {
							t.Fatalf("%d calls (%v), want at most %d", m.calls(), m.sizes, bound)
						}
					}},
			)
		}
	}
	for _, kind := range []string{"memory", "chunks", "mixed"} {
		for _, pass := range []string{"projection", "backfill"} {
			for _, row := range rows {
				kind, pass, row := kind, pass, row
				t.Run(kind+"/"+pass+"/"+row.name, func(t *testing.T) {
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
					if bad < 0 {
						m.fix()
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
