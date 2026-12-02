package integration

// H6 (docs/adr/h6-erasure-design.md of the platform; ADR-0001 D82): the unified erasure API (idempotent, four eyes, no 404 for
// "nothing to erase", the subject kept only as an HMAC), the HOST-only redaction route, the member's delete of a memory as a
// real erasure, the write barrier for a subject under erasure, the clean-up of idempotency keys and the audit subject, and the
// scan: after a subject erasure no table carries the subject id except the erasure record itself.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/identity"
)

var h6Seq atomic.Int64

// h6Env is an env with the sources memory needs and the H6 principals: two erasers of tenant A (eli, eva), one of tenant B (fay),
// the HOST service (hostsvc: reader, writer, and the role of the HOST-only route).
func h6Env(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "assistant", "displayName": "Assistant", "kind": "agent", "trust": "informational"})
	if err := e.addUser("zed-q7f3", "cmi-reader", "cmi-writer"); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) ownerConn() *pgx.Conn {
	e.t.Helper()
	c, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func key() string { return fmt.Sprintf("k-%d-%d", time.Now().UnixNano(), h6Seq.Add(1)) }

// requestErasure asks as who and returns the status and the body.
func (e *env) requestErasure(who string, body map[string]any) (int, map[string]any) {
	e.t.Helper()
	return e.call("POST", "/api/v1/erasures", who, body, "Idempotency-Key", key())
}

// erased requests as eli, approves as eva and returns the erasure (status pending); the purge is the worker's.
func (e *env) erased(body map[string]any) map[string]any {
	e.t.Helper()
	er := e.must(201, "POST", "/api/v1/erasures", "eli", body, "Idempotency-Key", key())
	return e.must(200, "POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "eva", nil)
}

func (e *env) purged(body map[string]any) map[string]any {
	e.t.Helper()
	er := e.erased(body)
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		e.t.Fatal(err)
	}
	return e.must(200, "GET", "/api/v1/erasures/"+er["erasureId"].(string), "eli", nil)
}

func TestH6ErasureIsIdempotentAndNeedsASecondEraser(t *testing.T) {
	e := h6Env(t)
	body := map[string]any{"subject": "zed-q7f3", "reason": "left the company"}
	// only an eraser: not an administrator, not a writer
	e.must(403, "POST", "/api/v1/erasures", "alice", body, "Idempotency-Key", key())
	e.must(403, "POST", "/api/v1/erasures", "bob", body, "Idempotency-Key", key())
	// the key is required
	e.must(422, "POST", "/api/v1/erasures", "eli", body)
	k1 := key()
	er := e.must(201, "POST", "/api/v1/erasures", "eli", body, "Idempotency-Key", k1)
	if er["status"] != "awaiting_approval" || er["requestedBy"] != "eli" {
		t.Fatalf("%v", er)
	}
	id := er["erasureId"].(string)
	if strings.Contains(fmt.Sprint(er), "zed-q7f3") {
		t.Fatalf("the answer names the subject: %v", er)
	}
	// nothing takes effect before the approval: the subject's memory is readable, and still written
	now := e.now
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:0", "subject", "zed-q7f3", "Zed likes the harbour depot.", "internal", now))
	if recs := e.must(200, "GET", "/v1/memory/records?scopeKind=subject&scopeId=zed-q7f3", "alice", nil)["records"].([]any); len(recs) != 1 || recs[0].(map[string]any)["content"] == "[erased]" {
		t.Fatalf("an unapproved erasure hid something: %v", recs)
	}
	// the same key and request: the same erasure; another key, the same subject: the same erasure
	if again := e.must(200, "POST", "/api/v1/erasures", "eli", body, "Idempotency-Key", k1); again["erasureId"] != id {
		t.Fatalf("%v", again)
	}
	if again := e.must(200, "POST", "/api/v1/erasures", "eva", body, "Idempotency-Key", key()); again["erasureId"] != id {
		t.Fatalf("%v", again)
	}
	// the same key for another request is a conflict
	e.must(409, "POST", "/api/v1/erasures", "eli", map[string]any{"subject": "someone-else", "reason": "x"}, "Idempotency-Key", k1)
	// four eyes
	e.must(409, "POST", "/api/v1/erasures/"+id+"/approve", "eli", nil)
	e.must(403, "POST", "/api/v1/erasures/"+id+"/approve", "alice", nil)
	e.must(404, "POST", "/api/v1/erasures/"+id+"/approve", "fay", nil)
	e.must(404, "GET", "/api/v1/erasures/"+id, "fay", nil)
	got := e.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "eva", nil)
	if got["status"] != "pending" || got["approvedBy"] != "eva" {
		t.Fatalf("%v", got)
	}
	// approving again is the same answer
	if again := e.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "eva", nil); again["status"] != "pending" {
		t.Fatalf("%v", again)
	}
	e.must(409, "POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "zed-q7f3", "Written during the erasure.", "internal", now))
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	if got := e.must(200, "GET", "/api/v1/erasures/"+id, "eli", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	// the refusal ends with the erasure
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:2", "subject", "zed-q7f3", "Written after the erasure.", "internal", now))
	// a request that selects nothing (here the first subject has been erased; the subject below never wrote anything) ends verified too
	// the erasure keeps the subject only as an HMAC, and says so with the requester and the approver
	conn := e.ownerConn()
	var rowText string
	var hm *string
	if err := conn.QueryRow(context.Background(), `SELECT row_to_json(erasures)::text, subject_hmac FROM erasures WHERE id = $1`, id).Scan(&rowText, &hm); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rowText, "zed-q7f3") || strings.Contains(rowText, "left the company") || hm == nil || len(*hm) < 32 {
		t.Fatalf("the kept record: %s", rowText)
	}
	// a repeat after the end is still the same one
	if again := e.must(200, "POST", "/api/v1/erasures", "eli", body, "Idempotency-Key", key()); again["erasureId"] != id || again["status"] != "verified" {
		t.Fatalf("%v", again)
	}
	// not an id: 404, not an error of the database
	e.must(404, "GET", "/api/v1/erasures/not-an-id", "eli", nil)
	e.must(404, "POST", "/api/v1/erasures/not-an-id/approve", "eva", nil)
	// the same key twice for an erasure that is not of a subject: the same erasure
	kk := key()
	first := e.must(201, "POST", "/api/v1/erasures", "eli", map[string]any{"ref": "order:9", "reason": "twice"}, "Idempotency-Key", kk)
	if second := e.must(200, "POST", "/api/v1/erasures", "eli", map[string]any{"ref": "order:9", "reason": "twice"}, "Idempotency-Key", kk); second["erasureId"] != first["erasureId"] {
		t.Fatalf("%v %v", first, second)
	}
	// an erasure of a subject nobody wrote about verifies too, whatever the selector
	if got := e.purged(map[string]any{"ref": "order:none", "reason": "nothing matches"}); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if got := e.purged(map[string]any{"recordIds": []string{"00000000-0000-4000-8000-000000000001"}, "reason": "no such record"}); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
}

func TestH6AnEraserCannotEraseThemselves(t *testing.T) {
	e := h6Env(t)
	e.must(409, "POST", "/api/v1/erasures", "eli", map[string]any{"subject": "eli", "reason": "myself"}, "Idempotency-Key", key())
	var n int
	if err := e.ownerConn().QueryRow(context.Background(), `SELECT count(*) FROM erasures`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
}

func TestH6ConcurrentIdenticalRequestsMakeOneErasure(t *testing.T) {
	e := h6Env(t)
	var wg sync.WaitGroup
	var created, existing atomic.Int64
	ids := make(chan string, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			who := []string{"eli", "eva"}[i%2]
			st, out := e.call("POST", "/api/v1/erasures", who, map[string]any{"subject": "race-subject", "reason": "left"}, "Idempotency-Key", key())
			switch st {
			case 201:
				created.Add(1)
			case 200:
				existing.Add(1)
			default:
				t.Errorf("status %d %v", st, out)
				return
			}
			ids <- out["erasureId"].(string)
		}(i)
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	var n int
	if err := e.ownerConn().QueryRow(context.Background(), `SELECT count(*) FROM erasures`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if created.Load() != 1 || existing.Load() != 11 || len(seen) != 1 || n != 1 {
		t.Fatalf("created %d, existing %d, ids %d, rows %d", created.Load(), existing.Load(), len(seen), n)
	}
}

func hostRedact(e *env, who string, body map[string]any) (int, map[string]any) {
	return e.call("POST", "/internal/v1/hosts/redactions", who, body)
}

func resultOf(t *testing.T, out map[string]any, list, idKey, id string) map[string]any {
	t.Helper()
	for _, x := range out[list].([]any) {
		m := x.(map[string]any)
		if m[idKey] == id {
			return m
		}
	}
	t.Fatalf("no result for %s in %v", id, out)
	return nil
}

func TestH6TheHostRouteRedactsPackagesAndErasesRunMemories(t *testing.T) {
	e := h6Env(t)
	now := e.now
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "carol", "Carol collects parcels at the harbour depot.", "internal", now))
	secret := "Carol's door code is 4417-QUARTZ."
	runA := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:abc", "subject", "carol", secret, "internal", now))
	runB := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:keep", "subject", "carol", "Carol said she likes mornings, from another run.", "internal", now))

	pc := e.must(200, "POST", "/v1/context/resolve", "carol", map[string]any{"query": "guessablequestion about the harbour depot", "purpose": "carol asks"})
	ph := e.must(200, "POST", "/v1/context/resolve", "hostsvc", map[string]any{"query": "hostquestion about the harbour depot", "scope": map[string]any{"kind": "subject", "id": "carol"}, "purpose": "host asks"})
	pd := e.must(200, "POST", "/v1/context/resolve", "dan", map[string]any{"query": "danquestion about parcels", "purpose": "dan asks"})
	pcID, phID, pdID := pc["packageId"].(string), ph["packageId"].(string), pd["packageId"].(string)
	oldDigest := pc["digest"].(string)

	// only HOST's service identity: not a writer, not an administrator, not an eraser, not a reader
	for _, who := range []string{"bob", "alice", "eli", "carol"} {
		if st, _ := hostRedact(e, who, map[string]any{"packageIds": []string{pcID}, "runRefs": []string{}}); st != 403 {
			t.Fatalf("%s: %d", who, st)
		}
	}
	unknown := "00000000-0000-4000-8000-0000000000aa"
	st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{pcID, phID, unknown}, "runRefs": []string{"run:abc", "run:nothing"}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if resultOf(t, out, "packages", "id", pcID)["status"] != "redacted" || resultOf(t, out, "packages", "id", phID)["status"] != "redacted" || resultOf(t, out, "packages", "id", unknown)["status"] != "not_found" {
		t.Fatalf("%v", out)
	}
	if r := resultOf(t, out, "runRefs", "ref", "run:abc"); r["status"] != "erased" || r["records"] != 1.0 {
		t.Fatalf("%v", out)
	}
	if resultOf(t, out, "runRefs", "ref", "run:nothing")["status"] != "none" {
		t.Fatalf("%v", out)
	}
	// the query and the purpose are gone, and the digest no longer confirms a guessed question
	conn := e.ownerConn()
	for _, id := range []string{pcID, phID} {
		var doc, digest string
		if err := conn.QueryRow(context.Background(), `SELECT document, digest FROM context_packages WHERE id = $1`, id).Scan(&doc, &digest); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(doc, "guessablequestion") || strings.Contains(doc, "hostquestion") || strings.Contains(doc, "carol asks") || strings.Contains(doc, "host asks") {
			t.Fatalf("the package keeps the question: %s", doc)
		}
		if digest == oldDigest || digest == ph["digest"] {
			t.Fatalf("the digest of %s is unchanged: %s", id, digest)
		}
	}
	// a guess is a document with the guessed query: the stored digest is not the digest of any such document
	var origDoc map[string]any
	_ = json.Unmarshal([]byte(fmt.Sprint(mustJSON(pc["package"]))), &origDoc)
	sum := sha256.Sum256([]byte(mustJSON(pc["package"])))
	var storedDigest string
	var storedRedacted bool
	if err := conn.QueryRow(context.Background(), `SELECT digest, redacted FROM context_packages WHERE id = $1`, pcID).Scan(&storedDigest, &storedRedacted); err != nil {
		t.Fatal(err)
	}
	if storedDigest == oldDigest || !storedRedacted || storedDigest == "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("%s %v", storedDigest, storedRedacted)
	}
	// and the package is no longer the member's (it names a marker): the member gets a 404, like for any package that is not theirs
	e.must(404, "GET", "/v1/context/packages/"+pcID, "carol", nil)
	// dan's package, which was not listed, is untouched
	if got := e.must(200, "GET", "/v1/context/packages/"+pdID, "dan", nil); got["digest"] != pd["digest"] || got["redacted"] != false {
		t.Fatalf("%v", got)
	}
	// the memory of the run: the text, the vector and the search vector are gone, not just revoked; the other run's is not touched
	var content, model string
	var hasVec bool
	var search string
	var erasureID *string
	if err := conn.QueryRow(context.Background(), `SELECT content, coalesce(embedding_model, ''), embedding IS NOT NULL, search::text, erasure_id::text FROM memory_records WHERE id = $1`, runA["recordId"]).Scan(&content, &model, &hasVec, &search, &erasureID); err != nil {
		t.Fatal(err)
	}
	if content != "[erased]" || hasVec || search != "" || erasureID == nil || strings.Contains(strings.ToLower(search), "quartz") {
		t.Fatalf("content %q vector %v search %q erasure %v", content, hasVec, search, erasureID)
	}
	if err := conn.QueryRow(context.Background(), `SELECT content FROM memory_records WHERE id = $1`, runB["recordId"]).Scan(&content); err != nil || strings.Contains(content, "[erased]") {
		t.Fatalf("%q %v", content, err)
	}
	var leaks int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM memory_records WHERE content LIKE '%QUARTZ%' OR structured::text LIKE '%QUARTZ%' OR prov_ref = 'run:abc'`).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("%d %v", leaks, err)
	}
	// idempotent: the same call again is the same answer, and nothing breaks
	st, out2 := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{pcID, phID, unknown}, "runRefs": []string{"run:abc", "run:nothing"}})
	if st != 200 || resultOf(t, out2, "packages", "id", pcID)["status"] != "redacted" || resultOf(t, out2, "runRefs", "ref", "run:abc")["status"] != "none" {
		t.Fatalf("%d %v", st, out2)
	}
	// malformed input is an answer, not a 500
	for _, bad := range []map[string]any{
		{"packageIds": []string{"not-a-uuid"}, "runRefs": []string{}},
		{"packageIds": []string{pcID + "'; DROP TABLE x;--"}, "runRefs": []string{}},
		{"packageIds": []string{}, "runRefs": []string{"abc"}},
		{"packageIds": []string{}, "runRefs": []string{"run:"}},
		{"packageIds": []string{}, "runRefs": []string{"run:" + strings.Repeat("x", 300)}},
		{"packageIds": []string{}, "runRefs": []string{}},
	} {
		if st, out := hostRedact(e, "hostsvc", bad); st != 422 {
			t.Fatalf("%v: %d %v", bad, st, out)
		}
	}
	// the lists are capped
	many := make([]string, 1001)
	for i := range many {
		many[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	}
	if st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": many, "runRefs": []string{}}); st != 422 {
		t.Fatalf("%d %v", st, out)
	}
	refs := make([]string, 1001)
	for i := range refs {
		refs[i] = fmt.Sprintf("run:%d", i)
	}
	if st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{}, "runRefs": refs}); st != 422 {
		t.Fatalf("%d %v", st, out)
	}
	// the cap itself is accepted
	if st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": many[:1000], "runRefs": []string{}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	// another tenant's HOST cannot touch these packages: they are not found there
	if err := func() error {
		tok, err := identity.DevToken([]byte(devSecret), profile, "hostsvc", e.tenantB, []string{"cmi-host", "cmi-writer"}, time.Hour)
		e.tokens["hostsvcB"] = tok
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	if st, out := hostRedact(e, "hostsvcB", map[string]any{"packageIds": []string{pdID}, "runRefs": []string{}}); st != 200 || resultOf(t, out, "packages", "id", pdID)["status"] != "not_found" {
		t.Fatalf("%d %v", st, out)
	}
	if got := e.must(200, "GET", "/v1/context/packages/"+pdID, "dan", nil); got["redacted"] != false {
		t.Fatal("another tenant redacted a package")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestH6AMembersDeleteOfAMemoryIsARealErasure(t *testing.T) {
	e := h6Env(t)
	now := e.now
	mine := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:7", "subject", "carol", "Carol keeps the spare key under the blue pot 3318-OPAL.", "internal", now))
	other := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:8", "subject", "dan", "Dan keeps his spare key at the office.", "internal", now))
	if st, _ := e.call("POST", "/v1/memory/revoke", "carol", map[string]any{"recordId": other["recordId"], "reason": "not mine"}); st != 404 {
		t.Fatalf("another member's record: %d", st)
	}
	out := e.must(200, "POST", "/v1/memory/revoke", "carol", map[string]any{"recordId": mine["recordId"], "reason": "delete"})
	if out["revoked"] != 1.0 {
		t.Fatalf("%v", out)
	}
	conn := e.ownerConn()
	var content, status string
	var hasVec bool
	var search string
	var erasureID *string
	if err := conn.QueryRow(context.Background(), `SELECT content, status, embedding IS NOT NULL, search::text, erasure_id::text FROM memory_records WHERE id = $1`, mine["recordId"]).Scan(&content, &status, &hasVec, &search, &erasureID); err != nil {
		t.Fatal(err)
	}
	if content != "[erased]" || hasVec || search != "" || erasureID == nil {
		t.Fatalf("content %q status %s vector %v search %q erasure %v", content, status, hasVec, search, erasureID)
	}
	var s string
	if err := conn.QueryRow(context.Background(), `SELECT content FROM memory_records WHERE id = $1`, other["recordId"]).Scan(&s); err != nil || strings.Contains(s, "[erased]") {
		t.Fatalf("%q %v", s, err)
	}
	// the erasure is a record of the D20 machinery: verified, with the requester
	var st2, by string
	if err := conn.QueryRow(context.Background(), `SELECT status, requested_by FROM erasures WHERE id = $1::uuid`, *erasureID).Scan(&st2, &by); err != nil || st2 != "verified" || by != "carol" {
		t.Fatalf("%s %s %v", st2, by, err)
	}
	// deleting it again finds nothing
	if st, _ := e.call("POST", "/v1/memory/revoke", "carol", map[string]any{"recordId": mine["recordId"], "reason": "again"}); st != 404 {
		t.Fatalf("again: %d", st)
	}
}

func TestH6ASubjectUnderErasureTakesNoWritesAndLateMemoriesAreErased(t *testing.T) {
	e := h6Env(t)
	now := e.now
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:5", "subject", "zed-q7f3", "Zed's first note.", "internal", now))
	er := e.erased(map[string]any{"subject": "zed-q7f3", "reason": "left"})
	// during the erasure: refused
	if st, out := e.call("POST", "/v1/memory/records", "bob", memory("orders", "order:6", "subject", "zed-q7f3", "Zed's second note, written during the erasure.", "internal", now)); st != 409 {
		t.Fatalf("%d %v", st, out)
	}
	// another subject is not affected
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:7", "subject", "carol", "Carol's note.", "internal", now))
	// a memory that got in around the barrier (a write in flight when it was set) is found by the purge
	conn := e.ownerConn()
	if _, err := conn.Exec(context.Background(), `INSERT INTO memory_records (id, tenant_id, source_id, scope_kind, scope_id, kind, content, tags, prov_ref, prov_observed_at, prov_recorded_by, valid_from, sensitivity, search, created_by)
		SELECT gen_random_uuid(), tenant_id, source_id, 'subject', 'zed-q7f3', 'semantic', 'a straggler, TOPAZ-5521', '{}', 'order:late', now(), 'run_1', now(), 'internal', to_tsvector('simple', 'topaz'), 'bob' FROM memory_records LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	if got := e.must(200, "GET", "/api/v1/erasures/"+er["erasureId"].(string), "eli", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	var left int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM memory_records WHERE scope_kind = 'subject' AND (content <> '[erased]' OR erasure_id IS NULL OR search::text <> '') AND content NOT LIKE 'Carol%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d memories of the subject survive verified: %v", left, err)
	}
	// the subject's records no longer sit in a scope that names them
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM memory_records WHERE scope_id = 'zed-q7f3'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records still in the subject's scope: %v", left, err)
	}
}

func TestH6TheErasureCleansIdempotencyKeysAndTheAuditSubject(t *testing.T) {
	e := h6Env(t)
	now := e.now
	// the subject's own write, and a write about them by another, each under a key
	e.must(201, "POST", "/v1/memory/records", "zed-q7f3", memory("orders", "order:9", "tenant", "", "A tenant note by Zed.", "internal", now), "Idempotency-Key", "zed-own-1")
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:10", "subject", "zed-q7f3", "About Zed.", "internal", now), "Idempotency-Key", "bob-about-zed-1")
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:11", "subject", "carol", "About Carol.", "internal", now), "Idempotency-Key", "bob-about-carol-1")
	// HOST verifies a package of the subject: the audit row names the subject in its detail (requestedBy), and no erased record explains it
	zp := e.must(200, "POST", "/v1/context/resolve", "zed-q7f3", map[string]any{"query": "qzxvwk jhgfdsl", "purpose": "zed asks"})
	e.must(200, "POST", "/v1/context/packages/"+zp["packageId"].(string)+"/verify", "hostsvc", nil)
	conn := e.ownerConn()
	var before int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM idempotency_keys WHERE subject = 'zed-q7f3' OR response::text LIKE '%zed-q7f3%'`).Scan(&before); err != nil || before != 2 {
		t.Fatalf("setup: %d %v", before, err)
	}
	var auditBefore int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE subject = 'zed-q7f3'`).Scan(&auditBefore); err != nil || auditBefore == 0 {
		t.Fatalf("setup: %d %v", auditBefore, err)
	}
	got := e.purged(map[string]any{"subject": "zed-q7f3", "reason": "left"})
	if got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	var keys, carolKeys, auditLeft, marked int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM idempotency_keys WHERE subject = 'zed-q7f3' OR response::text LIKE '%zed-q7f3%'`).Scan(&keys); err != nil || keys != 0 {
		t.Fatalf("%d idempotency keys survive: %v", keys, err)
	}
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM idempotency_keys WHERE key = 'bob-about-carol-1'`).Scan(&carolKeys); err != nil || carolKeys != 1 {
		t.Fatalf("another subject's key was purged: %d %v", carolKeys, err)
	}
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE subject = 'zed-q7f3' OR detail::text LIKE '%zed-q7f3%'), count(*) FILTER (WHERE subject LIKE 'erased-%') FROM audit_events`).Scan(&auditLeft, &marked); err != nil || auditLeft != 0 || marked < auditBefore {
		t.Fatalf("audit: %d rows name the subject, %d marked (%d before): %v", auditLeft, marked, auditBefore, err)
	}
}

func TestH6VerifyWorksForHostAndKeepsItsVisibility(t *testing.T) {
	e := h6Env(t)
	now := e.now
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "carol", "Carol prefers morning pickup slots.", "internal", now))
	pc := e.must(200, "POST", "/v1/context/resolve", "carol", map[string]any{"query": "morning pickup slots"})
	id := pc["packageId"].(string)
	// HOST verifies with its own credential
	v := e.must(200, "POST", "/v1/context/packages/"+id+"/verify", "hostsvc", nil)
	if v["packageId"] != id || len(v["items"].([]any)) == 0 {
		t.Fatalf("%v", v)
	}
	// the member and an administrator still can; another member, and another tenant, cannot
	e.must(200, "POST", "/v1/context/packages/"+id+"/verify", "carol", nil)
	e.must(200, "POST", "/v1/context/packages/"+id+"/verify", "alice", nil)
	e.must(404, "POST", "/v1/context/packages/"+id+"/verify", "dan", nil)
	e.must(404, "POST", "/v1/context/packages/"+id+"/verify", "erin", nil)
	// HOST's verify does not become HOST's read of the package itself
	e.must(404, "GET", "/v1/context/packages/"+id, "hostsvc", nil)
	// and it is audited as a read of another's package
	var n int
	if err := e.ownerConn().QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE action = 'package.read_other' AND subject = 'hostsvc' AND resource_id = $1`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
}

// scanTables counts, per table, the rows whose text carries the needle (every column, through the row's text form).
func scanTables(t *testing.T, conn *pgx.Conn, needle string, except ...string) map[string]int {
	t.Helper()
	ctx := context.Background()
	rows, err := conn.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	out := map[string]int{}
	skip := map[string]bool{}
	for _, x := range except {
		skip[x] = true
	}
	for _, tb := range tables {
		if skip[tb] {
			continue
		}
		var n int
		if err := conn.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %q WHERE %q::text LIKE $1`, tb, tb), "%"+needle+"%").Scan(&n); err != nil {
			t.Fatalf("%s: %v", tb, err)
		}
		if n > 0 {
			out[tb] = n
		}
	}
	return out
}

func TestH6AfterASubjectErasureNoTableNamesTheSubject(t *testing.T) {
	e := h6Env(t)
	kbSources(e)
	now := e.now
	subj := "zed-q7f3"
	// what the subject's life leaves in CMI: memory in their scope (written by HOST, by the subject; naming them as the recorder), a
	// tenant record whose ACL names them, their reads (packages), a personal document, an administrator's note on them, a unit
	rec := memory("orders", "order:21", "subject", subj, "Zed's allergy to hazelnut.", "internal", now)
	rec["provenance"].(map[string]any)["recordedBy"] = subj
	e.must(201, "POST", "/v1/memory/records", "bob", rec, "Idempotency-Key", "scan-1")
	acl := memory("orders", "order:22", "tenant", "", "The depot rota for the week.", "internal", now)
	acl["acl"] = map[string]any{"subjects": []string{subj, "carol"}}
	e.must(201, "POST", "/v1/memory/records", "bob", acl)
	own := memory("orders", "order:23", "tenant", "", "A tenant note that Zed wrote.", "internal", now)
	own["provenance"].(map[string]any)["recordedBy"] = subj
	e.must(201, "POST", "/v1/memory/records", subj, own, "Idempotency-Key", "scan-2")
	pk := e.must(200, "POST", "/v1/context/resolve", subj, map[string]any{"query": "hazelnut allergy depot rota", "purpose": "zed asks"})
	e.must(201, "POST", "/v1/knowledge/documents", subj, kbDoc("member-notes", "kb://me/zed-note", "", "zed personal note about hazelnut"))
	e.must(200, "PUT", "/api/v1/units", "alice", map[string]any{"kind": "team", "id": "depot", "displayName": "Depot", "roles": []string{}, "members": []string{subj, "carol"}})
	revoked := e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:24", "subject", "carol", "A note Zed will revoke.", "internal", now))
	e.must(200, "POST", "/v1/memory/revoke", "alice", map[string]any{"recordId": revoked["recordId"], "reason": "x"})
	conn := e.ownerConn()
	if _, err := conn.Exec(context.Background(), `UPDATE memory_records SET revoked_by = $1 WHERE id = $2`, subj, revoked["recordId"]); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE sources SET created_by = $1 WHERE name = 'orders'`,
		`UPDATE units SET updated_by = $1`,
		`UPDATE memory_records SET created_by = $1 WHERE content = 'A note Zed will revoke.'`,
	} {
		if _, err := conn.Exec(context.Background(), q, subj); err != nil {
			t.Fatal(err)
		}
	}
	if before := scanTables(t, conn, subj, "erasures"); len(before) < 5 {
		t.Fatalf("the scenario leaves too little to scan: %v", before)
	}
	oldDigest := pk["digest"].(string)
	// a package of the subject that cites nothing is redacted by the subject's erasure alone (no erased item to find it by)
	empty := e.must(200, "POST", "/v1/context/resolve", subj, map[string]any{"query": "qzxvwk jhgfdsl", "purpose": "zed asks again", "entities": []map[string]any{{"type": "customer", "id": "nobody-0"}}})
	if len(items(empty)) != 0 {
		t.Fatalf("setup: %v", items(empty))
	}

	got := e.purged(map[string]any{"subject": subj, "reason": "left the company"})
	if got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if left := scanTables(t, conn, subj, "erasures"); len(left) != 0 {
		t.Fatalf("tables that still name the subject after the erasure: %v", left)
	}
	// the erasure record itself keeps no plaintext either, only the HMAC
	if left := scanTables(t, conn, subj); len(left) != 0 {
		t.Fatalf("the erasure record keeps the subject: %v", left)
	}
	// the subject's package, read by the marker's owner... the digest is no longer the one a guess could reproduce
	var digest string
	if err := conn.QueryRow(context.Background(), `SELECT digest FROM context_packages WHERE id = $1`, pk["packageId"]).Scan(&digest); err != nil || digest == oldDigest {
		t.Fatalf("digest %s (was %s) %v", digest, oldDigest, err)
	}
	if err := conn.QueryRow(context.Background(), `SELECT digest FROM context_packages WHERE id = $1`, empty["packageId"]).Scan(&digest); err != nil || digest == empty["digest"] {
		t.Fatalf("the digest of a package that cited nothing is unchanged: %s %v", digest, err)
	}
	// what is not the subject's stays: Carol's records, the tenant record (the ACL still lets Carol read it)
	var n int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM memory_records WHERE content IN ('The depot rota for the week.', 'A tenant note that Zed wrote.')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
}
