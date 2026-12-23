package integration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
	"idp-cmi/internal/embedding"
)

// ADR-0001 D101: a write commits first and is embedded after. No transaction and no connection waits for the embedding endpoint (the rule of
// D80, which the writes of memory broke), and nothing the endpoint does or fails to do changes the answer.

// duringEmbed runs do before each call of the embedder, while the caller waits for its vectors.
type duringEmbed struct {
	embedding.Embedder
	do func(ctx context.Context, texts []string) error
}

func (d *duringEmbed) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := d.do(ctx, texts); err != nil {
		return nil, err
	}
	return d.Embedder.Embed(ctx, texts)
}

// eachWrite is every write that ends in a vector, on a database of its own: prepared up to the write itself, which gives the ids it made. A write
// that waits for something it does not get ends after ten seconds.
func eachWrite(t *testing.T, poolSize string, test func(t *testing.T, e *env, table string, write func() []string)) {
	for _, path := range everyRoute {
		for _, key := range []string{"", "k1"} {
			name := routeName(path)
			if key != "" {
				name += ", under a key"
			}
			t.Run(name, func(t *testing.T) {
				k := newKeyed(t, envWithPool(t, poolSize), path)
				test(t, k.e, k.table, func() []string { return []string{created(k.e, path, k.who, k.body, key)} })
			})
		}
	}
	t.Run("a shared record", func(t *testing.T) {
		e := envWithPool(t, poolSize)
		keyedSources(e, "alice")
		e.must(200, "PUT", "/api/v1/units", "alice", map[string]any{"kind": "team", "id": "lane", "displayName": "Lane", "members": []string{"carol"}})
		id := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r1", "subject", "carol", "likes tea", "internal", e.now))["recordId"].(string)
		test(t, e, "memory_records", func() []string {
			return []string{created(e, "/v1/memory/records/"+id+"/share", "carol", map[string]any{"scope": map[string]any{"kind": "team", "id": "lane"}, "reason": "useful"}, "")}
		})
	})
	t.Run("a consolidation", func(t *testing.T) { // the store's own method: the route holds a connection for its work lock all along
		e := envWithPool(t, poolSize)
		keyedSources(e, "alice")
		for _, what := range []string{"asked for tea", "asked for tea again"} {
			m := memory("assistant", "r1", "thread", "thr", what, "internal", e.now)
			m["kind"] = "episodic"
			e.must(201, "POST", "/v1/memory/records", "bob", m)
		}
		groups, err := e.store.ConsolidationGroups(context.Background(), e.tenantA, 2, &cmi.Scope{Kind: "thread", ID: "thr"})
		if err != nil || len(groups) != 1 {
			t.Fatalf("%d groups, %v", len(groups), err)
		}
		test(t, e, "memory_records", func() []string {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c, err := e.store.Consolidate(ctx, e.tenantA, groups[0], "assistant", "fake", []string{"likes tea", "asks twice"}, nil)
			if err != nil || len(c.OutputIDs) != 2 {
				t.Fatalf("%+v %v", c, err)
			}
			return c.OutputIDs
		})
	})
}

// created is what a POST made.
func created(e *env, path, who string, body map[string]any, key string) string {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a := <-e.send(ctx, path, who, body, key)
	if a.err != nil || a.status != 201 || a.id() == "" {
		e.t.Fatalf("%s: %v, want 201", path, a)
	}
	return a.id()
}

func envWithPool(t *testing.T, size string) *env {
	ownerURL, serviceURL := scratchDB(t)
	if size != "" {
		serviceURL += map[bool]string{true: "&", false: "?"}[strings.Contains(serviceURL, "?")] + "pool_max_conns=" + size
	}
	return newEnvOn(t, ownerURL, serviceURL)
}

// withoutVector counts the rows of what was written that have no vector.
func withoutVector(e *env, table string, ids []string) (n int) {
	e.t.Helper()
	q := `SELECT count(*) FILTER (WHERE embedding IS NULL), count(*) FROM memory_records WHERE id = ANY($1::uuid[])`
	if table == "knowledge_documents" {
		q = `SELECT count(*) FILTER (WHERE embedding IS NULL), count(*) FROM knowledge_chunks WHERE document_id = ANY($1::uuid[])`
	}
	var all int
	owner(e, func(c *pgx.Conn) error { return c.QueryRow(context.Background(), q, ids).Scan(&n, &all) })
	if all < len(ids) {
		e.t.Fatalf("%d rows for %v", all, ids)
	}
	return n
}

// 1. While a text is embedded the store holds no connection, and so no transaction and no lock. Every write makes one call: the statements of a
// consolidation go together.
func TestNoConnectionIsHeldWhileAWriteIsEmbedded(t *testing.T) {
	eachWrite(t, "", func(t *testing.T, e *env, _ string, write func() []string) {
		var held []int32
		e.store.Embedder = &duringEmbed{e.embedder, func(context.Context, []string) error {
			held = append(held, e.store.Pool.Stat().AcquiredConns())
			return nil
		}}
		write()
		if len(held) != 1 || held[0] != 0 {
			t.Errorf("connections held at each call of the embedder: %v, want one call and none held", held)
		}
	})
}

// One connection is enough for every write, with its vector.
func TestEveryWriteAndItsVectorNeedOneConnection(t *testing.T) {
	eachWrite(t, "1", func(t *testing.T, e *env, table string, write func() []string) {
		if n := e.store.Pool.Config().MaxConns; n != 1 {
			t.Fatalf("the pool has %d connections", n)
		}
		if n := withoutVector(e, table, write()); n != 0 {
			t.Errorf("%d rows without a vector", n)
		}
	})
}

// 2. What was written has its vector when the write is answered: no worker runs here.
func TestAWriteHasItsVectorWhenItIsAnswered(t *testing.T) {
	eachWrite(t, "", func(t *testing.T, e *env, table string, write func() []string) {
		if n := withoutVector(e, table, write()); n != 0 {
			t.Errorf("%d rows without a vector", n)
		}
	})
}

// 3. Where nothing is written nothing is embedded: a fact that is the current one already, and a replay.
func TestNothingIsEmbeddedWhereNothingIsWritten(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		first := k.write("k1")
		k.wrote("the write", first)
		embedder := k.counting()
		k.replayed("the same again", k.write("k1"), first.id())
		k.embedded("a replay", embedder, 0)
		if k.path == "/v1/memory/facts" {
			if a := k.write("k2"); a.body["outcome"] != "unchanged" {
				t.Errorf("the same value under another key: %v", a)
			}
			k.embedded("an unchanged fact", embedder, 0)
		}
	})
}

// D29: what is above the tenant's external-model ceiling does not go to the embedder. That no vector is stored for it does not show this: the
// write of the vector has the ceiling as a condition of its own.
func TestNothingAboveTheCeilingGoesToTheEmbedder(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		k.e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("public")) // the requests are internal
		embedder := k.counting()
		k.wrote("the write", k.write("k1"))
		k.embedded("above the ceiling", embedder, 0)
	})
}

// 4. What changed while the text was embedded decides: each case changes one thing, so that each condition of the write is there for a case.
func TestAVectorIsNotWrittenOverWhatChangedMeanwhile(t *testing.T) {
	for _, c := range []struct {
		name, sql string
		vector    string // the model of the vector that is there in the end
	}{
		{"nothing changed", `SELECT 1`, "fake-bow"},
		{"a newer version", `UPDATE memory_records SET version = version + 1 WHERE content = 'likes tea'`, ""},
		{"another status", `UPDATE memory_records SET status = 'disputed' WHERE content = 'likes tea'`, ""},
		{"an erasure", `UPDATE memory_records SET erasure_id = (SELECT id FROM erasures LIMIT 1) WHERE content = 'likes tea'`, ""},
		{"a lower ceiling", `UPDATE tenant_policies SET external_model_ceiling = 'public'`, ""},
		{"a vector of the projection's", `UPDATE memory_records SET embedding = '{1}', embedding_model = 'the projection was first' WHERE content = 'likes tea'`, "the projection was first"},
		{"a failure of the projection's", `UPDATE memory_records SET embed_error = 'x', embed_error_model = 'fake-bow', embed_attempts = 3, embed_retry_at = now() WHERE content = 'likes tea'`, "fake-bow"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			keyedSources(e, "alice")
			e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("internal"))
			other := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r0", "subject", "dan", "likes coffee", "internal", e.now))["recordId"]
			e.erased(map[string]any{"recordIds": []any{other}, "reason": "x"})
			conn := ownerConn(t, e)
			e.store.Embedder = &duringEmbed{e.embedder, func(ctx context.Context, _ []string) error {
				_, err := conn.Exec(ctx, c.sql)
				if err != nil {
					t.Error(err)
				}
				return nil
			}}
			id := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r1", "subject", "carol", "likes tea", "internal", e.now))["recordId"]
			var model string
			var failed bool
			if err := conn.QueryRow(context.Background(), `SELECT CASE WHEN embedding IS NULL THEN '' ELSE embedding_model END, embed_error IS NOT NULL OR embed_attempts <> 0 OR embed_retry_at IS NOT NULL FROM memory_records WHERE id = $1`, id).Scan(&model, &failed); err != nil {
				t.Fatal(err)
			}
			if model != c.vector || failed {
				t.Errorf("the vector there is of %q (a failure is recorded: %v), want %q and none", model, failed, c.vector)
			}
		})
	}
}

func policyWithCeiling(external string) map[string]any {
	return map[string]any{"readerCeiling": "internal", "writerCeiling": "confidential", "defaultMemoryTtlDays": 0, "packageTtlSeconds": 3600, "externalModelCeiling": external}
}

// The projection and the backfill look at the ceiling when they read a record, and again when they write its vector.
func TestTheLoopsWriteNoVectorAboveACeilingLoweredMeanwhile(t *testing.T) {
	for name, pass := range map[string]func(*env) (int, error){
		"the projection": func(e *env) (int, error) { return e.store.Project(context.Background(), 100) },
		"the backfill":   func(e *env) (int, error) { return e.store.BackfillEmbeddings(context.Background(), 100) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			keyedSources(e, "alice")
			e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("internal"))
			e.store.Embedder = nil
			id := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r1", "subject", "carol", "likes tea", "internal", e.now))["recordId"].(string)
			calls := 0
			e.store.Embedder = &duringEmbed{e.embedder, func(context.Context, []string) error {
				calls++
				sqlAsOwner(t, e, `UPDATE tenant_policies SET external_model_ceiling = 'public'`)
				return nil
			}}
			if _, err := pass(e); err != nil || calls == 0 {
				t.Fatalf("%d calls of the embedder, %v", calls, err)
			}
			if withoutVector(e, "memory_records", []string{id}) != 1 {
				t.Error("the record has a vector although it is above the ceiling")
			}
		})
	}
}

// A document's vectors are made before its transaction: they are dropped when the document is above the ceiling by then.
func TestADocumentAboveACeilingLoweredMeanwhileHasNoVectors(t *testing.T) {
	e := newEnv(t)
	keyedSources(e, "alice")
	e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("internal"))
	e.store.Embedder = &duringEmbed{e.embedder, func(context.Context, []string) error {
		sqlAsOwner(t, e, `UPDATE tenant_policies SET external_model_ceiling = 'public'`)
		return nil
	}}
	id := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://keys", "", "Keys are issued at the depot desk."))["documentId"].(string)
	if withoutVector(e, "knowledge_documents", []string{id}) != 1 {
		t.Error("the document has a vector although it is above the ceiling")
	}
}

// A policy that is being changed at that moment is waited for: SetPolicy clears the vectors above the new ceiling that it can see, and would not
// see one that is written beside it.
func TestAPolicyThatIsBeingChangedIsWaitedFor(t *testing.T) {
	for _, path := range []string{"/v1/memory/records", "/api/v1/knowledge/documents"} {
		t.Run(routeName(path), func(t *testing.T) {
			k := newKeyed(t, newEnv(t), path)
			k.e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("internal"))
			conn := ownerConn(t, k.e)
			committed := make(chan struct{})
			var once sync.Once
			k.e.store.Embedder = &duringEmbed{k.e.embedder, func(context.Context, []string) error {
				once.Do(func() {
					if _, err := conn.Exec(context.Background(), `BEGIN; UPDATE tenant_policies SET external_model_ceiling = 'public'`); err != nil {
						t.Error(err)
					}
					go func() { // the change is committed when somebody waits for it, or nobody did
						defer close(committed)
						for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
							var n int
							if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&n); err != nil || n > 0 {
								break
							}
						}
						if _, err := conn.Exec(context.Background(), `COMMIT`); err != nil {
							t.Error(err)
						}
					}()
				})
				return nil
			}}
			a := k.write("k1")
			k.wrote("the write", a)
			select {
			case <-committed:
			case <-time.After(10 * time.Second):
				t.Fatal("the policy was not changed: nothing was embedded")
			}
			if withoutVector(k.e, k.table, []string{a.id()}) != 1 {
				t.Error("there is a vector above the ceiling that was being set")
			}
		})
	}
}

// 5. The endpoint fails: the write is answered as ever, nothing is recorded against the row, and the projection makes up for it.
func TestAWriteOutlivesAFailingEmbedder(t *testing.T) {
	eachWrite(t, "", func(t *testing.T, e *env, table string, write func() []string) {
		e.store.Embedder = &duringEmbed{e.embedder, func(context.Context, []string) error { return errors.New("connection refused") }}
		ids := write()
		if n := withoutVector(e, table, ids); n != len(ids) {
			t.Errorf("%d of %d rows without a vector", n, len(ids))
		}
		if n := count(t, ownerConn(t, e), `SELECT (SELECT count(*) FROM memory_records WHERE embed_attempts <> 0 OR embed_retry_at IS NOT NULL OR embed_error IS NOT NULL)
			+ (SELECT count(*) FROM knowledge_chunks WHERE embed_attempts <> 0 OR embed_retry_at IS NOT NULL OR embed_error IS NOT NULL)`); n != 0 {
			t.Errorf("%d rows have a failure recorded: the backfill would pass them over", n)
		}
		e.store.Embedder = e.embedder
		if _, err := e.store.Project(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
		if n := withoutVector(e, table, ids); n != 0 {
			t.Errorf("%d rows without a vector after the projection", n)
		}
	})
}

// 6. The caller leaves while the record is embedded. It is stored by then: the write is counted as what it is, and a retry finds it.
func TestACallerWhoLeavesWhileTheWriteIsEmbedded(t *testing.T) {
	for _, path := range memoryRoutes {
		t.Run(routeName(path), func(t *testing.T) {
			k := newKeyed(t, newEnv(t), path)
			reached := make(chan struct{})
			k.e.store.Embedder = &duringEmbed{k.e.embedder, func(ctx context.Context, _ []string) error {
				close(reached)
				<-ctx.Done()
				return ctx.Err()
			}}
			had := k.e.writes()
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			sent := k.send(ctx, "k1")
			select {
			case <-reached:
			case <-time.After(10 * time.Second):
				t.Fatal("the write does not reach the embedder")
			}
			leave()
			if a := k.get(sent); a.err == nil {
				t.Fatalf("the caller was answered: %v", a)
			}
			answered := func(status string) float64 {
				n, _ := k.e.series(`idp_cmi_http_requests_total{route="POST ` + path + `",status="` + status + `"}`)
				return n
			}
			k.until("the request has ended", func() bool { return answered("201")+answered("499")+answered("500") > 0 })
			if answered("201") != 1 {
				t.Errorf("counted as 499 %v times and as 500 %v times, want one 201", answered("499"), answered("500"))
			}
			k.gained("a write whose caller left after it", had, "stored")
			k.has("after the caller left", 1)
			k.e.store.Embedder = k.e.embedder
			var id string
			var embedded bool
			if err := ownerConn(t, k.e).QueryRow(context.Background(), `SELECT id::text, embedding IS NOT NULL FROM memory_records`).Scan(&id, &embedded); err != nil {
				t.Fatal(err)
			}
			if embedded {
				t.Error("the record has a vector")
			}
			k.replayed("the retry", k.write("k1"), id)
			k.has("after the retry", 1)
		})
	}
}

// 7. The step has a deadline of its own, 3 seconds unless it is set (less than the 5 seconds idp-host gives a write): a caller waits for a slow endpoint so long and no longer.
func TestAWriteDoesNotWaitForASlowEmbedder(t *testing.T) {
	for _, c := range []struct {
		set, atLeast, atMost time.Duration
	}{
		{0, 2700 * time.Millisecond, 4500 * time.Millisecond}, // the default: over before a caller with 5 seconds gives up
		{100 * time.Millisecond, 100 * time.Millisecond, 3 * time.Second},
	} {
		t.Run(c.set.String(), func(t *testing.T) {
			k := newKeyed(t, newEnv(t), "/v1/memory/records")
			k.e.store.WriteEmbedTimeout = c.set
			k.e.store.Embedder = &duringEmbed{k.e.embedder, func(ctx context.Context, _ []string) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(12 * time.Second): // a slow endpoint, not one that never answers
					return nil
				}
			}}
			start := time.Now()
			a := k.write("k1")
			k.wrote("the write", a)
			if took := time.Since(start); took < c.atLeast || took > c.atMost {
				t.Errorf("answered after %v, want within [%v, %v]", took.Round(time.Millisecond), c.atLeast, c.atMost)
			}
			if withoutVector(k.e, k.table, []string{a.id()}) != 1 {
				t.Error("the record has a vector")
			}
		})
	}
}

// Eight writes at once may be at the embedder; one more is not made to wait, and is the projection's.
func TestTheWritesAtTheEmbedderAreFew(t *testing.T) {
	const most = 8
	e := newEnv(t)
	keyedSources(e, "alice")
	var calls atomic.Int32
	release := make(chan struct{})
	e.store.Embedder = &duringEmbed{e.embedder, func(ctx context.Context, _ []string) error {
		calls.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}}
	write := func(ctx context.Context, content string) (id string, err error) {
		a := <-e.send(ctx, "/v1/memory/records", "bob", memory("assistant", "r1", "subject", "carol", content, "internal", e.now), "")
		return a.id(), a.err
	}
	ids := make([]string, most)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], _ = write(context.Background(), "waits for the embedder")
		}()
	}
	for end := time.Now().Add(4 * time.Second); calls.Load() < most && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	if n := calls.Load(); n != most {
		t.Errorf("%d writes are at the embedder, want %d", n, most)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ninth, err := write(ctx, "does not wait")
	if err != nil || ninth == "" {
		t.Errorf("the ninth write: %q %v", ninth, err)
	}
	if n := calls.Load(); n != most {
		t.Errorf("%d calls of the embedder after the ninth write, want %d", n, most)
	}
	close(release)
	wg.Wait()
	if n := withoutVector(e, "memory_records", ids); n != 0 {
		t.Errorf("%d of the eight have no vector", n)
	}
	if ninth != "" && withoutVector(e, "memory_records", []string{ninth}) != 1 {
		t.Error("the ninth has a vector")
	}
	last, err := write(context.Background(), "comes after them")
	if err != nil || withoutVector(e, "memory_records", []string{last}) != 0 {
		t.Errorf("a write after them (%q, %v) has no vector: the places were not given back", last, err)
	}
}

// A candidate has its vector from the write on: admitting it queues no projection, and it is found by meaning at once.
func TestACandidateIsFoundByMeaningOnceItIsAdmitted(t *testing.T) {
	e := newEnv(t)
	keyedSources(e, "alice")
	m := memory("assistant", "r1", "subject", "carol", "pickup every morning", "internal", e.now)
	m["status"] = "candidate"
	id := e.must(201, "POST", "/v1/memory/records", "bob", m)["recordId"].(string)
	if withoutVector(e, "memory_records", []string{id}) != 0 {
		t.Error("the candidate has no vector")
	}
	e.must(200, "POST", "/v1/memory/records/"+id+"/transitions", "alice", map[string]any{"to": "active", "reason": "confirmed"})
	its := items(e.must(200, "POST", "/v1/context/resolve", "carol", map[string]any{"query": "collections"})) // no word in common
	if !slices.ContainsFunc(its, func(it map[string]any) bool { return it["id"] == id && it["match"] == "semantic" }) {
		t.Errorf("not found by meaning: %v", its)
	}
}
