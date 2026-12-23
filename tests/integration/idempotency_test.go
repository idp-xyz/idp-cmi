package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/identity"
	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/authorization"
	"idp-cmi/internal/cmi"
)

// ADR-0001 D100, D101: on the four routes that take an Idempotency-Key, what is written and the key are one transaction, under a lock on the
// key. The tests look at the database as its owner does, and at the answer as the caller does.

// keyLock is how pg_locks shows the lock on a key: the class (the two-integer form has objsubid 2).
const keyLock = "advisory 72096/2"

// keyed is one of the routes with a request to write.
type keyed struct {
	e      *env
	path   string
	who    string
	table  string // where the write goes
	mine   string // the rows of it that are counted
	id     string // the field of the answer that names what was written
	source map[string]any
	body   map[string]any
}

func (k *keyed) document() bool { return k.table == "knowledge_documents" }

var memoryRoutes = []string{"/v1/memory/records", "/v1/memory/facts"}
var everyRoute = append(slices.Clone(memoryRoutes), "/v1/knowledge/documents", "/api/v1/knowledge/documents")

func routeName(path string) string {
	return strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", " ")
}

// onEveryRoute runs a test for each route, on a database of its own.
func onEveryRoute(t *testing.T, test func(t *testing.T, k *keyed)) {
	for _, path := range everyRoute {
		t.Run(routeName(path), func(t *testing.T) { test(t, newKeyed(t, newEnv(t), path)) })
	}
}

func newKeyed(t *testing.T, e *env, path string) *keyed {
	keyedSources(e, "alice")
	if strings.HasSuffix(path, "/documents") {
		k := &keyed{e: e, path: path, who: "bob", table: "knowledge_documents", mine: "true", id: "documentId", body: kbDoc("member-notes", "kb://me/keys", "", "Keys are issued at the depot desk.")}
		if path == "/api/v1/knowledge/documents" {
			k.who, k.body = "alice", kbDoc("handbook", "handbook://keys", "", "Keys are issued at the depot desk.")
		}
		k.source = k.body
		return k
	}
	k := &keyed{e: e, path: path, who: "bob", table: "memory_records", mine: "scope_id = 'carol'", id: "recordId", body: memory("assistant", "r1", "subject", "carol", "likes tea", "internal", e.now)}
	k.source = k.body["provenance"].(map[string]any)
	if path == "/v1/memory/facts" {
		k.body["key"], k.body["value"] = "drink", "tea"
		delete(k.body, "kind")
	}
	return k
}

// keyedSources registers the sources of the requests in the tenant of an administrator.
func keyedSources(e *env, admin string) {
	for name, kind := range map[string]string{"assistant": "agent", "member-notes": "user", "handbook": "document-store"} {
		e.must(201, "POST", "/api/v1/sources", admin, map[string]any{"name": name, "displayName": name, "kind": kind, "trust": "informational"})
	}
}

func (k *keyed) rows() int {
	k.e.t.Helper()
	var n int
	owner(k.e, func(c *pgx.Conn) error {
		return c.QueryRow(context.Background(), `SELECT count(*) FROM `+k.table+` WHERE `+k.mine).Scan(&n)
	})
	return n
}

// undone asserts that no transaction wrote anything and was rolled back: every write queues projection events, and a sequence does not go
// back with its transaction.
func (k *keyed) nothingUndone() {
	k.e.t.Helper()
	var given, there int
	owner(k.e, func(c *pgx.Conn) error {
		return c.QueryRow(context.Background(), `SELECT (SELECT last_value FROM projection_events_id_seq), (SELECT count(*) FROM projection_events)`).Scan(&given, &there)
	})
	if given != there {
		k.e.t.Errorf("%d projection events were made and %d are there: a request wrote before it found the answer", given, there)
	}
}

// counting makes the store count the texts that go to the embedder.
func (k *keyed) counting() *countingEmbedder {
	c := &countingEmbedder{inner: k.e.embedder}
	k.e.store.Embedder = c
	return c
}

func (k *keyed) embedded(what string, c *countingEmbedder, want int) {
	k.e.t.Helper()
	if n := c.n(); n != want {
		k.e.t.Errorf("%s: %d texts were embedded, want %d", what, n, want)
	}
}

// owner runs a query on a connection of its own, as the schema's owner.
func owner(e *env, do func(*pgx.Conn) error) {
	e.t.Helper()
	c, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer c.Close(context.Background())
	if err := do(c); err != nil {
		e.t.Fatal(err)
	}
}

type answer struct {
	status   int
	replayed bool
	body     map[string]any
	err      error
}

// id is the record or the document that an answer is about (a fact's record is inside the outcome).
func (a answer) id() string {
	b := a.body
	if r, ok := b["record"].(map[string]any); ok {
		b = r
	}
	if s, ok := b["documentId"].(string); ok {
		return s
	}
	s, _ := b["recordId"].(string)
	return s
}

func (a answer) String() string {
	return fmt.Sprintf("%d (replayed: %v, err: %v) %v", a.status, a.replayed, a.err, a.body)
}

// send sends the request under the key ("": without one) and gives the answer when it comes.
func (k *keyed) send(ctx context.Context, key string) <-chan answer {
	return k.e.send(ctx, k.path, k.who, k.body, key)
}

func (e *env) send(ctx context.Context, path, who string, body map[string]any, key string) <-chan answer {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", e.api.URL+path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+e.tokens[who])
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	out := make(chan answer, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		a := answer{status: resp.StatusCode, replayed: resp.Header.Get("Idempotent-Replayed") == "true"}
		a.err = json.NewDecoder(resp.Body).Decode(&a.body)
		out <- a
	}()
	return out
}

func (k *keyed) write(key string) answer {
	k.e.t.Helper()
	return k.get(k.send(context.Background(), key))
}

func (k *keyed) get(c <-chan answer) answer {
	k.e.t.Helper()
	select {
	case a := <-c:
		return a
	case <-time.After(20 * time.Second):
		k.e.t.Fatal("no answer within 20 s")
	}
	return answer{}
}

// wrote asserts an answer that says the record was stored now, replayed one that repeats an earlier answer.
func (k *keyed) wrote(what string, a answer) {
	k.e.t.Helper()
	if a.err != nil || a.status != 201 || a.replayed || a.id() == "" {
		k.e.t.Errorf("%s: %v, want 201 and a new record", what, a)
	}
}

func (k *keyed) replayed(what string, a answer, id string) {
	k.e.t.Helper()
	if a.err != nil || a.status != 200 || !a.replayed || a.id() != id {
		k.e.t.Errorf("%s: %v, want 200, Idempotent-Replayed and the record %s", what, a, id)
	}
}

func (k *keyed) has(what string, want int) {
	k.e.t.Helper()
	if n := k.rows(); n != want {
		k.e.t.Errorf("%s: %d rows in %s, want %d", what, n, k.table, want)
	}
}

// gained asserts what the six outcomes gained: one of the outcome, or nothing at all (""). Documents are not counted.
func (k *keyed) gained(what string, had [6]float64, outcome string) {
	k.e.t.Helper()
	if k.document() {
		outcome = ""
	}
	has := k.e.writes()
	for i, o := range writeOutcomes {
		want := 0.0
		if o == outcome {
			want = 1
		}
		if has[i]-had[i] != want {
			k.e.t.Errorf("%s: %s gained %v, want %v", what, o, has[i]-had[i], want)
		}
	}
}

func (k *keyed) until(what string, is func() bool) {
	k.e.t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			k.e.t.Fatalf("not within 20 s: %s", what)
		}
	}
}

// hold locks a table against writes (reads pass) until release.
func (k *keyed) hold(table string) (release func()) {
	k.e.t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, k.e.ownerURL)
	if err != nil {
		k.e.t.Fatal(err)
	}
	k.e.t.Cleanup(func() { c.Close(ctx) })
	if _, err := c.Exec(ctx, `BEGIN; LOCK TABLE `+table+` IN SHARE MODE`); err != nil {
		k.e.t.Fatal(err)
	}
	return func() {
		if _, err := c.Exec(ctx, `ROLLBACK`); err != nil {
			k.e.t.Error(err)
		}
	}
}

// waiting is what the sessions of this database wait for, and the backends that wait.
func (k *keyed) waiting() (what []string, pids []int32) {
	k.e.t.Helper()
	owner(k.e, func(c *pgx.Conn) error {
		rows, err := c.Query(context.Background(), `SELECT CASE WHEN locktype = 'relation' THEN relation::regclass::text ELSE locktype || ' ' || classid || '/' || objsubid END, pid
			FROM pg_locks WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) ORDER BY 1`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w string
			var pid int32
			if err := rows.Scan(&w, &pid); err != nil {
				return err
			}
			what, pids = append(what, w), append(pids, pid)
		}
		return rows.Err()
	})
	return what, pids
}

func (k *keyed) untilWaiting(want ...string) (pids []int32) {
	k.e.t.Helper()
	var what []string
	k.until(fmt.Sprintf("%d sessions wait", len(want)), func() bool { what, pids = k.waiting(); return len(what) >= len(want) })
	if !slices.Equal(what, want) {
		k.e.t.Errorf("the sessions wait for %v, want %v", what, want)
	}
	return pids
}

// gone waits until a backend has ended: what it had not committed is rolled back only then, and is not visible before.
func (k *keyed) gone(pid int32) {
	k.e.t.Helper()
	k.until("the backend of the request has ended", func() bool {
		var n int
		owner(k.e, func(c *pgx.Conn) error {
			return c.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&n)
		})
		return n == 0
	})
}

// left is how many requests of the route were answered 499.
func (k *keyed) left() float64 {
	n, _ := k.e.series(`idp_cmi_http_requests_total{route="POST ` + k.path + `",status="499"}`)
	return n
}

// 1. The key cannot be saved: the record is not there either, and the retry writes the only one.
func TestAWriteWhoseKeyIsNotSavedIsNotStored(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		sqlAsOwner(t, k.e, `REVOKE INSERT ON idempotency_keys FROM idp_cmi_app`)
		had := k.e.writes()
		if a := k.write("k1"); a.status != 500 || errCode(a.body) != "INTERNAL" {
			t.Errorf("saving the key fails: %v, want 500 INTERNAL", a)
		}
		k.gained("saving the key fails", had, "failed")
		k.has("after the failure", 0)
		sqlAsOwner(t, k.e, `GRANT INSERT ON idempotency_keys TO idp_cmi_app`)
		first := k.write("k1")
		k.wrote("the retry", first)
		k.has("after the retry", 1)
		k.replayed("once more", k.write("k1"), first.id())
		k.has("after the replay", 1)
	})
}

// 2. The caller leaves while the key is saved. The rows are counted when the backend is gone: while it waits, what it wrote is not committed,
// so nobody sees it whatever becomes of it.
func TestACallerWhoLeavesWhileTheKeyIsSavedStoresNothing(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		release := k.hold("idempotency_keys")
		had := k.e.writes()
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		sent := k.send(ctx, "k1")
		pids := k.untilWaiting("idempotency_keys")
		leave()
		if a := k.get(sent); a.err == nil {
			t.Fatalf("the caller was answered: %v", a)
		}
		k.until("the request has ended", func() bool { return k.left() == 1 })
		k.gained("the caller left", had, "")
		release()
		k.gone(pids[0])
		k.has("after the caller left", 0)
		k.wrote("the retry", k.write("k1"))
		k.has("after the retry", 1)
	})
}

// 3. Two requests with one key at once: the second waits for the key, not for the table, and repeats the first one's answer without writing
// anything first. That it finds the answer after the wait must not depend on the isolation level the database gives by default.
func TestTwoRequestsWithOneKeyAreOneWrite(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		for _, path := range everyRoute {
			t.Run(routeName(path)+", "+isolation, func(t *testing.T) {
				ownerURL, serviceURL := scratchDB(t)
				if _, err := pgxQuery(t, ownerURL, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET default_transaction_isolation = %L', current_database(), '`+isolation+`'); END $$`); err != nil {
					t.Fatal(err)
				}
				k := newKeyed(t, newEnvOn(t, ownerURL, serviceURL), path)
				release := k.hold(k.table)
				one := k.send(context.Background(), "k1")
				k.untilWaiting(k.table)
				two := k.send(context.Background(), "k1")
				k.untilWaiting(keyLock, k.table)
				release()
				first := k.get(one)
				k.wrote("the first", first)
				second := k.get(two)
				k.replayed("the second", second, first.id())
				if !reflect.DeepEqual(first.body, second.body) {
					t.Errorf("the replay is not the first answer:\n%v\n%v", first.body, second.body)
				}
				k.has("after both", 1)
				k.nothingUndone()
			})
		}
	}
}

// 4. A replica of the release before does not take the lock, and saves its key while this one writes (a rolling upgrade): this write is undone
// and the other's answer repeated.
func TestAKeySavedByAnotherReplicaMeanwhileIsReplayed(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		embedder := k.counting()
		release := k.hold(k.table)
		had := k.e.writes()
		sent := k.send(context.Background(), "k1")
		k.untilWaiting(k.table)
		raw, _ := json.Marshal(k.body)
		hash := sha256.Sum256(append([]byte("POST "+k.path+"\n"), raw...))
		owner(k.e, func(c *pgx.Conn) error {
			_, err := c.Exec(context.Background(), `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response) VALUES ($1, $2, 'k1', $3, 201, jsonb_build_object($4::text, 'the-other-replica-s'))`, k.e.tenantA, k.who, hex.EncodeToString(hash[:]), k.id)
			return err
		})
		release()
		k.replayed("the key is there by then", k.get(sent), "the-other-replica-s")
		k.gained("a replay", had, "")
		k.has("what this replica wrote", 0)
		if k.document() { // prepared once, before the transaction, and not again for the second try
			k.embedded("one document", embedder, 1)
		} else { // the text of a write that was undone does not leave
			k.embedded("an undone write", embedder, 0)
		}
	})
}

// A clash that the second try meets again is an error of the service, and never a 409: HOST takes a 409 as "already written". The row is hidden
// from the lookup here, so that the insert meets it every time.
func TestAKeyThatClashesTwiceIsAFailureAndNotAConflict(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		owner(k.e, func(c *pgx.Conn) error {
			_, err := c.Exec(context.Background(), `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response) VALUES ($1, $2, 'k1', 'h', 201, '{}')`, k.e.tenantA, k.who)
			return err
		})
		sqlAsOwner(t, k.e, `CREATE POLICY hide ON idempotency_keys AS RESTRICTIVE FOR SELECT USING (false)`)
		had := k.e.writes()
		if a := k.write("k1"); a.status != 500 || errCode(a.body) != "INTERNAL" {
			t.Errorf("answered %v, want 500 INTERNAL", a)
		}
		k.gained("a second clash", had, "failed")
		k.has("after the clashes", 0)
	})
}

// An answer that is not a 2xx undoes what was written, as an error does. No route answers so today; the store does not leave it to them.
func TestAKeyedWriteAnsweredWithoutA2xxStoresNothing(t *testing.T) {
	k := newKeyed(t, newEnv(t), "/v1/memory/records")
	embedder := k.counting()
	ctx := context.Background()
	rec := cmi.MemoryRecord{Scope: cmi.Scope{Kind: cmi.ScopeSubject, ID: "carol"}, Kind: cmi.KindSemantic, Content: "likes tea", Sensitivity: cmi.SensitivityInternal,
		Provenance: cmi.Provenance{Source: "assistant", Ref: "r1", ObservedAt: k.e.now}, Validity: cmi.Validity{ValidFrom: k.e.now}}
	once := func(answer int) (int, any, bool, error) {
		return k.e.store.WriteMemoryOnce(ctx, k.e.tenantA, "bob", "k1", "h", func(tx postgres.MemoryTx) (int, any, error) {
			_, err := tx.CreateMemory(ctx, rec, "bob", cmi.SensitivityInternal)
			return answer, "said", err
		})
	}
	if st, body, replayed, err := once(422); st != 422 || body != "said" || replayed || err != nil {
		t.Errorf("answered %d %v (replayed: %v, %v), want the 422 as it was given", st, body, replayed, err)
	}
	k.has("after a 422", 0)
	k.embedded("after a 422", embedder, 0) // the text of a write that was undone does not leave
	if st, _, replayed, err := once(201); st != 201 || replayed || err != nil {
		t.Errorf("the key again: %d (replayed: %v, %v), want 201: it was not used up", st, replayed, err)
	}
	k.has("after a 201", 1)
}

// 5. One connection is enough: nothing in a keyed write leaves its transaction for a second one, which would wait for ever here.
func TestAKeyedWriteNeedsOneConnection(t *testing.T) {
	for _, path := range everyRoute {
		t.Run(routeName(path), func(t *testing.T) {
			ownerURL, serviceURL := scratchDB(t)
			if !strings.Contains(serviceURL, "?") {
				serviceURL += "?"
			}
			k := newKeyed(t, newEnvOn(t, ownerURL, serviceURL+"&pool_max_conns=1"), path)
			if n := k.e.store.Pool.Config().MaxConns; n != 1 {
				t.Fatalf("the pool has %d connections", n)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			first := k.get(k.send(ctx, "k1"))
			k.wrote("the write", first)
			k.replayed("the replay", k.get(k.send(ctx, "k1")), first.id())
		})
	}
}

// 6. A refused write leaves its key free: the corrected request may use it.
func TestARefusedWriteDoesNotUseUpItsKey(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		registered := k.source["source"]
		k.source["source"] = "nobody-knows"
		if a := k.write("k1"); a.status != 409 || errCode(a.body) != "CONFLICT" {
			t.Errorf("a source that is not registered: %v, want 409", a)
		}
		k.has("after the refusal", 0)
		k.source["source"] = registered
		k.wrote("the corrected request", k.write("k1"))
		k.has("after it", 1)
	})
}

// 7. A fact that changed nothing is an answer like any other: it is kept with the key and repeated.
func TestAnUnchangedFactIsReplayed(t *testing.T) {
	k := newKeyed(t, newEnv(t), "/v1/memory/facts")
	first := k.write("k1")
	k.wrote("the fact", first)
	if a := k.write("k2"); a.status != 200 || a.replayed || a.body["outcome"] != "unchanged" || a.id() != first.id() {
		t.Errorf("the same value under another key: %v, want 200 unchanged, not a replay", a)
	}
	again := k.write("k2")
	k.replayed("that request again", again, first.id())
	if again.body["outcome"] != "unchanged" {
		t.Errorf("the replay says %v, want unchanged as the first answer did", again.body["outcome"])
	}
	k.has("after all three", 1)
}

// 8. A key is its tenant's: the same writer's same key in another tenant is another write.
func TestAKeyBelongsToItsTenant(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		first := k.write("k1")
		k.wrote("in the first tenant", first)
		roles := map[string][]string{"bob": {authorization.RoleWriter}, "alice": {authorization.RoleAdmin}}[k.who]
		tok, err := identity.DevToken([]byte(devSecret), profile, k.who, k.e.tenantB, roles, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		k.e.tokens[k.who] = tok
		keyedSources(k.e, "erin")
		second := k.write("k1")
		k.wrote("in the other tenant", second)
		if first.id() == second.id() {
			t.Errorf("both tenants have the record %s", first.id())
		}
		k.replayed("in the other tenant again", k.write("k1"), second.id())
		k.has("in both tenants", 2)
	})
}

// 9. A caller who leaves while waiting for the key goes without a trace, and the request that holds it does not notice.
func TestACallerWhoLeavesWhileWaitingForTheKey(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		release := k.hold(k.table)
		had := k.e.writes()
		one := k.send(context.Background(), "k1")
		k.untilWaiting(k.table)
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		two := k.send(ctx, "k1")
		k.untilWaiting(keyLock, k.table)
		leave()
		if a := k.get(two); a.err == nil {
			t.Fatalf("the caller was answered: %v", a)
		}
		k.until("the second request has ended", func() bool { return k.left() == 1 })
		k.gained("the second caller left", had, "")
		release()
		k.wrote("the first", k.get(one))
		k.gained("the first", had, "stored")
		k.has("after both", 1)
	})
}

// 10. The commit fails after every statement went through: nothing is there, and the caller is told so.
func TestAKeyedWriteWhoseCommitFailsStoresNothing(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		sqlAsOwner(t, k.e, `CREATE FUNCTION fail_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'the commit fails'; END $$`)
		sqlAsOwner(t, k.e, `CREATE CONSTRAINT TRIGGER fail_at_commit AFTER INSERT ON idempotency_keys DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_at_commit()`)
		had := k.e.writes()
		if a := k.write("k1"); a.status != 500 || errCode(a.body) != "INTERNAL" {
			t.Errorf("the commit fails: %v, want 500 INTERNAL", a)
		}
		k.gained("the commit fails", had, "failed")
		k.has("after the failure", 0)
		sqlAsOwner(t, k.e, `DROP TRIGGER fail_at_commit ON idempotency_keys`)
		k.wrote("the retry", k.write("k1"))
		k.has("after the retry", 1)
	})
}

// 11. A key is kept for 24 hours: after the sweep the same request is a new one. A fact with the same value changes nothing even so.
func TestAnExpiredKeyIsForgotten(t *testing.T) {
	onEveryRoute(t, func(t *testing.T, k *keyed) {
		first := k.write("k1")
		k.wrote("the write", first)
		sweep := func(age string) {
			sqlAsOwner(t, k.e, `UPDATE idempotency_keys SET created_at = now() - interval '`+age+`'`)
			if _, err := k.e.store.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		sweep("23 hours")
		k.replayed("after 23 hours", k.write("k1"), first.id())
		sweep("25 hours")
		a := k.write("k1")
		if k.path == "/v1/memory/facts" {
			if a.status != 200 || a.replayed || a.body["outcome"] != "unchanged" {
				t.Errorf("after 25 hours: %v, want 200 unchanged, not a replay", a)
			}
			k.has("after it", 1)
			return
		}
		k.wrote("after 25 hours", a)
		k.has("after it", 2)
	})
}

// 12. The two routes that write documents take a key too, in transactions of their own (deploy/observability/README.md, Known limits).
func TestADocumentIsReplayedUnderItsKey(t *testing.T) {
	for path, who := range map[string]string{"/api/v1/knowledge/documents": "alice", "/v1/knowledge/documents": "bob"} {
		t.Run("as "+who, func(t *testing.T) {
			e := newEnv(t)
			kbSources(e)
			doc := kbDoc("handbook", "handbook://keys", "", "Keys are issued at the depot desk.")
			if who == "bob" {
				doc = kbDoc("member-notes", "kb://me/keys", "", "Keys are issued at the depot desk.")
			}
			st, first, h := e.callH("POST", path, who, doc, "Idempotency-Key", "k1")
			if st != 201 || h.Get("Idempotent-Replayed") != "" {
				t.Fatalf("the write: %d %v", st, first)
			}
			st, again, h := e.callH("POST", path, who, doc, "Idempotency-Key", "k1")
			if st != 200 || h.Get("Idempotent-Replayed") != "true" || again["documentId"] != first["documentId"] {
				t.Errorf("the same again: %d %v %v, want 200, Idempotent-Replayed and the document %v", st, h, again, first["documentId"])
			}
			if n, err := pgxQuery(t, e.ownerURL, `SELECT id::text FROM knowledge_documents`); err != nil || len(n) != 1 {
				t.Errorf("%d documents (%v), want 1", len(n), err)
			}
		})
	}
}
