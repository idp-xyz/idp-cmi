package integration

// H6 after the independent review (ADR-0001 D82, the second round): personal-base writes are barred while an erasure runs and
// an erasure cannot verify over personal content that came after the barrier; a find's sought text does not survive redaction; HOST's
// run refs cover the facts under a run; a failed erasure does not strand the subject; a member's own delete does not keep them named;
// the stable error code; and the nits (legacy rows in the migration, the PDP purpose, the free text of the subject's audit rows).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/blob"
	"idp-cmi/adapters/identity"
	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/pdp"
)

const quinn = "quinn-5521"

func h6Quinn(t *testing.T) *env {
	t.Helper()
	e := h6Env(t)
	kbSources(e)
	if err := e.addUser(quinn); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestH6PersonalWritesAreBarredWhileTheErasureRunsWithAStableCode(t *testing.T) {
	e := h6Quinn(t)
	mem := &blob.Mem{}
	e.store.Originals = mem
	id := personalDoc(e, quinn, "first")
	// an erasure that runs but whose barrier did not catch the document (a write that was in flight when it was set): approved without it
	er := e.must(201, "POST", "/api/v1/erasures", "eli", map[string]any{"subject": quinn, "reason": "left"}, "Idempotency-Key", key())
	if _, err := e.ownerConn().Exec(context.Background(), `UPDATE erasures SET status = 'pending', approved_by = 'eva' WHERE id = $1`, er["erasureId"]); err != nil {
		t.Fatal(err)
	}
	// create
	st, out := e.call("POST", "/v1/knowledge/documents", quinn, kbDoc("member-notes", "kb://me/second", "", "quinnnote second"))
	if st != 409 || errCode(out) != "SUBJECT_ERASING" {
		t.Fatalf("create: %d %v", st, out)
	}
	// the original
	st, _, raw := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", quinn, "application/pdf", []byte("%PDF quinn"))
	if out := decodeBody(t, raw); st != 409 || errCode(out) != "SUBJECT_ERASING" {
		t.Fatalf("original: %d %v", st, out)
	}
	// the import
	st, _, imp := startImport(e, quinn, "knowledgeBase=me", zipOf(t, zmember{name: "a.md", data: []byte("# a\nquinnnote import")}))
	if st != 409 || errCode(imp) != "SUBJECT_ERASING" {
		t.Fatalf("import: %d %v", st, imp)
	}
	// memory, with the same code
	st, out = e.call("POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", quinn, "Quinn's note.", "internal", e.now))
	if st != 409 || errCode(out) != "SUBJECT_ERASING" {
		t.Fatalf("memory: %d %v", st, out)
	}
	// another member is not affected
	e.must(201, "POST", "/v1/knowledge/documents", "carol", kbDoc("member-notes", "kb://me/carol-note", "", "carol note"))
}

// The reviewer's scenario: the originals delete fails, the erasure is retrying with its content domain done, a note gets into the personal base
// through a gap in the barrier (here: with the barrier switched off for the moment), the store recovers: the erasure must not verify over a note
// that is alive and a base that still names the subject. While it retries the erasure is pending and the barrier is on.
func TestH6AnErasureDoesNotVerifyOverPersonalContentThatCameLate(t *testing.T) {
	e := h6Quinn(t)
	fs := &flaky{Mem: &blob.Mem{}}
	e.store.Originals = fs
	id := personalDoc(e, quinn, "one")
	if st, _, _ := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", quinn, "application/pdf", []byte("%PDF quinn one")); st != 200 {
		t.Fatal(st)
	}
	fs.deleteErr.Store(fail(errors.New("store unreachable")))
	er := e.erased(map[string]any{"subject": quinn, "reason": "left"})
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	if got := e.must(200, "GET", "/api/v1/erasures/"+er["erasureId"].(string), "eli", nil); got["status"] != "pending" || got["attempts"] != 1.0 {
		t.Fatalf("setup: a retrying erasure is pending, not failed: %v", got)
	}
	// a retrying erasure holds the barrier
	e.must(409, "POST", "/v1/knowledge/documents", quinn, kbDoc("member-notes", "kb://me/blocked", "", "quinnblocked"))
	conn := e.ownerConn()
	var hm string
	if err := conn.QueryRow(context.Background(), `SELECT subject_hmac FROM erasures WHERE id = $1`, er["erasureId"]).Scan(&hm); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(context.Background(), `UPDATE erasures SET subject_hmac = NULL WHERE id = $1`, er["erasureId"]); err != nil {
		t.Fatal(err)
	}
	e.must(201, "POST", "/v1/knowledge/documents", quinn, kbDoc("member-notes", "kb://me/late", "", "quinnlate arrived through a gap in the barrier"))
	if _, err := conn.Exec(context.Background(), `UPDATE erasures SET subject_hmac = $2 WHERE id = $1`, er["erasureId"], hm); err != nil {
		t.Fatal(err)
	}
	fs.deleteErr.Store(nil)
	for i := 0; i < 3; i++ {
		if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
			t.Fatal(err)
		}
	}
	got := e.must(200, "GET", "/api/v1/erasures/"+er["erasureId"].(string), "eli", nil)
	var alive int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM knowledge_chunks WHERE content LIKE '%quinnlate%' OR search::text LIKE '%quinnlate%'`).Scan(&alive); err != nil {
		t.Fatal(err)
	}
	if alive != 0 {
		t.Fatalf("status %v: the late note is alive (%d chunks)", got["status"], alive)
	}
	if got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if left := scanTables(t, conn, quinn); len(left) != 0 {
		t.Fatalf("tables that still name the subject: %v", left)
	}
}

// failed is for good (ADR-0001 D82): a retrying erasure is pending and a new request for the subject returns it; at the last attempt, and not one
// later, it is failed, holds nothing, and the next request is a new erasure that takes over.
func TestH6AFailedErasureIsTerminalAndANewRequestTakesOver(t *testing.T) {
	e := h6Quinn(t)
	fs := &flaky{Mem: &blob.Mem{}}
	e.store.Originals = fs
	id := personalDoc(e, quinn, "one")
	if st, _, _ := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", quinn, "application/pdf", []byte("%PDF quinn one")); st != 200 {
		t.Fatal(st)
	}
	fs.deleteErr.Store(fail(errors.New("store unreachable")))
	first := e.erased(map[string]any{"subject": quinn, "reason": "left"})
	e.store.RetryBackoff = time.Hour
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	// it fails once and is retrying: pending, and a new request for the subject returns it (200), not a second erasure
	if st, again := e.requestErasure("eva", map[string]any{"subject": quinn, "reason": "left"}); st != 200 || again["erasureId"] != first["erasureId"] || again["status"] != "pending" {
		t.Fatalf("%d %v", st, again)
	}
	// a retry waits its backoff
	if n, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil || n != 0 {
		t.Fatalf("the erasure was retried inside its backoff: %d %v", n, err)
	}
	e.store.RetryBackoff = 0
	for i := 0; i < 4; i++ { // attempts 2 to 5
		if n, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil || n != 1 {
			t.Fatalf("attempt %d: %d %v", i+2, n, err)
		}
	}
	conn := e.ownerConn()
	var status string
	var plain *string
	var attempts int
	if err := conn.QueryRow(context.Background(), `SELECT status, subject_plain, attempts FROM erasures WHERE id = $1`, first["erasureId"]).Scan(&status, &plain, &attempts); err != nil || status != "failed" || plain != nil || attempts != 5 {
		t.Fatalf("%s %v %d %v", status, plain, attempts, err)
	}
	// no sixth attempt
	if n, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil || n != 0 || fs.deletes.Load() != 5 {
		t.Fatalf("a failed erasure is retried: %d %v, %d deletes", n, err, fs.deletes.Load())
	}
	// the subject is not stuck: a new request is a new erasure, and it finishes what the failed one left
	fs.deleteErr.Store(nil)
	st, second := e.requestErasure("eli", map[string]any{"subject": quinn, "reason": "left, again"})
	if st != 201 || second["erasureId"] == first["erasureId"] {
		t.Fatalf("%d %v", st, second)
	}
	e.must(200, "POST", "/api/v1/erasures/"+second["erasureId"].(string)+"/approve", "eva", nil)
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	if got := e.must(200, "GET", "/api/v1/erasures/"+second["erasureId"].(string), "eli", nil); got["status"] != "verified" || len(fs.Keys()) != 0 {
		t.Fatalf("%v %v", got, fs.Keys())
	}
}

// One erasure that cannot be worked does not stop the others: not those behind it in its tenant, not the other tenants.
func TestH6AnErasureThatErrorsDoesNotHaltTheWorker(t *testing.T) {
	e := h6Env(t)
	conn := e.ownerConn()
	bad := e.erased(map[string]any{"subject": "s-bad", "reason": "left"})
	good := e.erased(map[string]any{"subject": "s-good", "reason": "left"})
	other := e.must(201, "POST", "/api/v1/erasures", "fay", map[string]any{"subject": "s-other", "reason": "left"}, "Idempotency-Key", key())
	e.must(200, "POST", "/api/v1/erasures/"+other["erasureId"].(string)+"/approve", "fia", nil)
	for _, q := range []string{
		`CREATE FUNCTION h6_boom() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$`,
		fmt.Sprintf(`CREATE TRIGGER h6_boom BEFORE UPDATE ON erasures FOR EACH ROW WHEN (OLD.id = '%s') EXECUTE FUNCTION h6_boom()`, bad["erasureId"]),
	} {
		if _, err := conn.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.store.PurgeAll(context.Background(), 5); err == nil {
		t.Fatal("the failure of one erasure is not reported")
	}
	for name, id := range map[string]any{"the one behind it in its tenant": good["erasureId"], "the other tenant's": other["erasureId"]} {
		var status string
		if err := conn.QueryRow(context.Background(), `SELECT status FROM erasures WHERE id = $1`, id).Scan(&status); err != nil || status != "verified" {
			t.Fatalf("%s is %s: %v", name, status, err)
		}
	}
}

func TestH6RedactionClearsWhatAFindSought(t *testing.T) {
	e := h6Env(t)
	kbSources(e)
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://depot", "", "The harbour depot closes at 17:30 sharp on weekdays."))
	find := func(who string) map[string]any {
		return e.must(200, "POST", "/v1/context/find", who, map[string]any{"documentId": d["documentId"], "text": "closes at 17:30", "purpose": "p"})
	}
	pc, pd := find("carol"), find("dan")
	if len(items(pc)) == 0 {
		t.Fatalf("setup: %v", pc)
	}
	conn := e.ownerConn()
	sought := func(id string) bool {
		var n int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM context_packages WHERE id = $1 AND (document LIKE '%17:30%' OR document LIKE '%closes at%' OR document LIKE '%"hits"%')`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	// HOST's route
	if st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{pc["packageId"].(string)}, "runRefs": []string{}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if sought(pc["packageId"].(string)) {
		t.Fatal("HOST's redaction keeps the text a find sought (in the excerpt or the hits)")
	}
	// the erasure of a subject (D57)
	e.purged(map[string]any{"subject": "dan", "reason": "left"})
	if sought(pd["packageId"].(string)) {
		t.Fatal("a subject's erasure keeps the text a find sought")
	}
}

func TestH6HostRunRefsCoverTheFactsUnderTheRunAndNotAnotherRun(t *testing.T) {
	e := h6Env(t)
	now := e.now
	plain := func(ref, content string) map[string]any {
		return e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", ref, "subject", "carol", content, "internal", now))
	}
	fact := func(ref, key, value string) map[string]any {
		body := memory("assistant", ref, "subject", "carol", "Carol's "+key+" is "+value, "internal", now)
		body["key"], body["value"] = key, value
		delete(body, "kind")
		return e.must(201, "POST", "/v1/memory/facts", "bob", body)["record"].(map[string]any)
	}
	a, c := plain("run:12", "alpha text"), plain("run:123", "gamma text")
	b, d := fact("run:12/fact/colour", "colour", "teal"), fact("run:123/fact/size", "size", "large")
	st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{}, "runRefs": []string{"run:12"}})
	if st != 200 || resultOf(t, out, "runRefs", "ref", "run:12")["records"] != 2.0 {
		t.Fatalf("%d %v", st, out)
	}
	conn := e.ownerConn()
	erasedOf := func(id any) bool {
		var content string
		if err := conn.QueryRow(context.Background(), `SELECT content FROM memory_records WHERE id = $1`, id).Scan(&content); err != nil {
			t.Fatal(err)
		}
		return content == "[erased]"
	}
	if !erasedOf(a["recordId"]) || !erasedOf(b["recordId"]) {
		t.Fatal("the run's own memory and its facts are not both erased")
	}
	if erasedOf(c["recordId"]) || erasedOf(d["recordId"]) {
		t.Fatal("run:12 took run:123 with it")
	}
}

func TestH6ASubjectErasureAlsoRemovesTheirOwnDeletesFromTheKeptRecords(t *testing.T) {
	e := h6Quinn(t)
	rec := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:5", "subject", quinn, "Quinn's note to delete.", "internal", e.now))
	e.must(200, "POST", "/v1/memory/revoke", quinn, map[string]any{"recordId": rec["recordId"], "reason": "private reason of quinn"})
	conn := e.ownerConn()
	if left := scanTables(t, conn, quinn); len(left) == 0 {
		t.Fatalf("setup: nothing names the member after their delete")
	}
	got := e.purged(map[string]any{"subject": quinn, "reason": "left"})
	if got["status"] != "verified" || got["requestedBy"] != "eli" || got["approvedBy"] != "eva" {
		t.Fatalf("%v", got)
	}
	if left := scanTables(t, conn, quinn); len(left) != 0 {
		t.Fatalf("tables that still name the member after their erasure (the kept records included): %v", left)
	}
}

func TestH6TheErasureReasonDoesNotReachThePDPOrItsAudit(t *testing.T) {
	e := h6Env(t)
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"result": {"allow": false}}`))
	}))
	defer srv.Close()
	e.host.PDP = &pdp.Client{URL: srv.URL, HTTP: srv.Client()}
	defer func() { e.host.PDP = nil }()
	e.must(403, "POST", "/api/v1/erasures", "eli", map[string]any{"subject": "someone", "reason": "the member Someone Else left"}, "Idempotency-Key", key())
	_ = asked
	var detail string
	if err := e.ownerConn().QueryRow(context.Background(), `SELECT detail::text FROM audit_events WHERE action = 'pdp.deny' ORDER BY id DESC LIMIT 1`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(detail, "Someone") || !strings.Contains(detail, `"purpose": "erasure"`) && !strings.Contains(detail, `"purpose":"erasure"`) {
		t.Fatalf("the deny audit: %s", detail)
	}
}

func TestH6ASubjectErasureScrubsTheFreeTextOfTheirAuditRows(t *testing.T) {
	e := h6Quinn(t)
	conn := e.ownerConn()
	for _, a := range []string{"memory.share", "memory.transition", "knowledge.revoke", "memory.revoke"} {
		if _, err := conn.Exec(context.Background(), `INSERT INTO audit_events (tenant_id, subject, action, resource_id, detail) VALUES ($1, $2, $3, 'x', '{"reason": "QUINNFREETEXT", "to": "revoked"}')`, e.tenantA, quinn, a); err != nil {
			t.Fatal(err)
		}
	}
	e.purged(map[string]any{"subject": quinn, "reason": "left"})
	var n int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE detail::text LIKE '%QUINNFREETEXT%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d audit rows keep the subject's own words: %v", n, err)
	}
}

// Rows an earlier build left: the reasons of erasures in the audit become digests, a subject erasure that was not finished is given its HMAC
// (the barrier and the uniqueness), and nothing keeps the reason or the subject of a verified one.
func TestH6MigrationScrubsAndBackfillsLegacyErasures(t *testing.T) {
	base := os.Getenv("IDP_TEST_PG_OWNER_URL")
	if base == "" {
		t.Skip("IDP_TEST_PG_OWNER_URL not set (make test-integration)")
	}
	ctx := context.Background()
	super, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer super.Close(ctx)
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "idp_cmi_mig_" + hex.EncodeToString(b)
	if _, err := super.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), base)
		if err == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
			c.Close(context.Background())
		}
	})
	u, _ := url.Parse(base)
	u.Path = "/" + name
	ownerURL := u.String()
	if _, err := postgres.MigrateUpTo(ctx, ownerURL, 22); err != nil {
		t.Fatal(err)
	}
	tenant, err := postgres.SeedTenant(ctx, ownerURL, "", "acme")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	legacy := func(subject, status, at string) string {
		id := postgres.NewUUID()
		exec(`INSERT INTO erasures (id, tenant_id, requested_by, reason, selector, status, created_at) VALUES ($1, $2, 'alice', 'left Acme', $3, $4, $5::timestamptz)`,
			id, tenant, fmt.Sprintf(`{"subject": %q, "reason": "left Acme"}`, subject), status, at)
		return id
	}
	gaveUp := legacy("old-sub-3", "failed", "2026-10-01T10:00:00Z")
	exec(`UPDATE erasures SET attempts = 5 WHERE id = $1`, gaveUp)
	retrying := legacy("old-sub-4", "failed", "2026-10-02T10:00:00Z")
	exec(`UPDATE erasures SET attempts = 2 WHERE id = $1`, retrying)
	exec(`INSERT INTO audit_events (tenant_id, subject, action, resource_id, detail) VALUES ($1, 'alice', 'pdp.deny', NULL, '{"action": "erasure.request", "purpose": "the member Old Name left", "reason": ""}')`, tenant)
	pending := legacy("old-sub-1", "pending", "2026-11-01T10:00:00Z")
	dupe := legacy("old-sub-1", "pending", "2026-11-02T10:00:00Z")
	verified := legacy("old-sub-2", "verified", "2026-11-03T10:00:00Z")
	exec(`INSERT INTO audit_events (tenant_id, subject, action, resource_id, detail) VALUES ($1, 'alice', 'erasure.request', $2, '{"records": 1, "reason": "left Acme"}')`, tenant, pending)
	exec(`INSERT INTO audit_events (tenant_id, subject, action, resource_id, detail) VALUES ($1, 'carol', 'memory.revoke_own', 'x', '{"reason": "my private reason"}')`, tenant)
	if applied, err := postgres.Migrate(ctx, ownerURL); err != nil || len(applied) == 0 {
		t.Fatalf("%v %v", applied, err)
	}
	var key []byte
	if err := conn.QueryRow(ctx, `SELECT key FROM tenant_keys WHERE tenant_id = $1`, tenant).Scan(&key); err != nil {
		t.Fatal(err)
	}
	hm := func(id string) *string {
		var h *string
		if err := conn.QueryRow(ctx, `SELECT subject_hmac FROM erasures WHERE id = $1`, id).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	// of two unfinished erasures of one subject exactly one (the latest) holds the HMAC
	hp, hd := hm(pending), hm(dupe)
	if (hp == nil) == (hd == nil) {
		t.Fatalf("one of two erasures of a subject must hold its HMAC: %v %v", hp, hd)
	}
	if h := hd; h == nil || *h != postgres.SubjectHMAC(key, "old-sub-1") {
		t.Fatalf("the unfinished erasure has no (or a wrong) HMAC: %v", h)
	}
	if h := hm(verified); h == nil || *h != postgres.SubjectHMAC(key, "old-sub-2") {
		t.Fatalf("the verified erasure has no (or a wrong) HMAC: %v", h)
	}
	// a legacy erasure that failed for good keeps no subject in the clear and has its HMAC (a later takeover finds its targets); one that
	// may still be retried keeps it, the purge needs it
	var plainGaveUp, plainRetrying *string
	if err := conn.QueryRow(ctx, `SELECT (SELECT subject_plain FROM erasures WHERE id = $1), (SELECT subject_plain FROM erasures WHERE id = $2)`, gaveUp, retrying).Scan(&plainGaveUp, &plainRetrying); err != nil {
		t.Fatal(err)
	}
	if plainGaveUp != nil || plainRetrying == nil || *plainRetrying != "old-sub-4" {
		t.Fatalf("subject_plain of a failed erasure: gave up %v, retrying %v", plainGaveUp, plainRetrying)
	}
	if h := hm(gaveUp); h == nil || *h != postgres.SubjectHMAC(key, "old-sub-3") {
		t.Fatalf("the erasure that gave up has no HMAC: %v", h)
	}
	var denyLeft int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'pdp.deny' AND detail::text LIKE '%Old Name%'`).Scan(&denyLeft); err != nil || denyLeft != 0 {
		t.Fatalf("%d pdp.deny rows keep an erasure reason: %v", denyLeft, err)
	}
	var rows, auditLeft int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM erasures WHERE row_to_json(erasures)::text LIKE '%Acme%' OR (status = 'verified' AND row_to_json(erasures)::text LIKE '%old-sub-2%')`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d erasures keep a reason or a verified subject: %v", rows, err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE detail::text LIKE '%left Acme%' OR detail::text LIKE '%private reason%'`).Scan(&auditLeft); err != nil || auditLeft != 0 {
		t.Fatalf("%d audit rows keep a reason: %v", auditLeft, err)
	}
	// the barrier works for the unfinished one
	if err := postgres.EnsureLogin(ctx, ownerURL, "idp_cmi_it_svc", "it-service-password"); err != nil {
		t.Fatal(err)
	}
	su, _ := url.Parse(ownerURL)
	su.User = url.UserPassword("idp_cmi_it_svc", "it-service-password")
	e := newEnvOn(t, ownerURL, su.String())
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
	if st, out := e.call("POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "old-sub-1", "x", "internal", time.Now())); st != 409 || errCode(out) != "SUBJECT_ERASING" {
		t.Fatalf("%d %v", st, out)
	}
}

// A redacted package is an index of the item ids that came back, not text: the member still exists after a deleted conversation or an erased
// colleague's packages, and the passages they read are data about them (ADR-0001 D82, the supplement's change to item 2).
func TestH6ARedactedPackageHoldsNoExcerptOfAnyKind(t *testing.T) {
	e := h6Env(t)
	kbSources(e)
	d := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://depot", "", "The harbour depot closes at 17:30 sharp on weekdays. Parcels wait nine days."))
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "carol", "Carol collects parcels at the harbour depot, gate ZULU-77.", "internal", e.now))
	mk := func(who string) (read, resolve map[string]any) {
		read = e.must(200, "POST", "/v1/context/read", who, map[string]any{"documentId": d["documentId"], "purpose": "p"})
		resolve = e.must(200, "POST", "/v1/context/resolve", who, map[string]any{"query": "harbour depot parcels", "purpose": "p"})
		if len(items(read)) == 0 || len(items(resolve)) == 0 {
			t.Fatalf("setup: %v %v", items(read), items(resolve))
		}
		return
	}
	conn := e.ownerConn()
	holdsText := func(id string) bool {
		var n int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM context_packages WHERE id = $1 AND (document LIKE '%17:30%' OR document LIKE '%harbour%' OR document LIKE '%ZULU-77%' OR document LIKE '%nine days%' OR document LIKE '%"hits"%')`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	cr, cs := mk("carol")
	dr, ds := mk("dan")
	// the items are still there, as ids
	if st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{cr["packageId"].(string), cs["packageId"].(string)}, "runRefs": []string{}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	for _, p := range []map[string]any{cr, cs} {
		if holdsText(p["packageId"].(string)) {
			t.Fatalf("HOST's redaction keeps text of a %v package", p["package"].(map[string]any)["purpose"])
		}
		var refs string
		if err := conn.QueryRow(context.Background(), `SELECT item_refs::text FROM context_packages WHERE id = $1`, p["packageId"]).Scan(&refs); err != nil || refs == "[]" {
			t.Fatalf("the item ids are gone: %s %v", refs, err)
		}
	}
	e.purged(map[string]any{"subject": "dan", "reason": "left"})
	for _, p := range []map[string]any{dr, ds} {
		if holdsText(p["packageId"].(string)) {
			t.Fatal("a subject's erasure keeps text of a read or resolve package")
		}
	}
}

// After HOST has redacted the packages of a deleted conversation they are tied to no one: requested_by and every scope that names the
// requester become one marker for the request; the member no longer gets or verifies them, and the member's other packages are untouched.
func TestH6ARedactedPackageIsNoLongerTiedToTheMember(t *testing.T) {
	e := h6Env(t)
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "carol", "Carol collects parcels at the harbour depot.", "internal", e.now))
	resolve := func(q string) map[string]any {
		return e.must(200, "POST", "/v1/context/resolve", "carol", map[string]any{"query": q, "purpose": "p", "scope": map[string]any{"kind": "subject", "id": "carol"}})
	}
	gone1, gone2, kept := resolve("harbour depot parcels"), resolve("depot collection"), resolve("parcels")
	id1, id2, idk := gone1["packageId"].(string), gone2["packageId"].(string), kept["packageId"].(string)
	if st, out := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{id1, id2}, "runRefs": []string{}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	conn := e.ownerConn()
	markers := map[string]bool{}
	for _, id := range []string{id1, id2} {
		var by, doc string
		if err := conn.QueryRow(context.Background(), `SELECT requested_by, document FROM context_packages WHERE id = $1`, id).Scan(&by, &doc); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(by, "deleted-") || strings.Contains(by, "carol") || strings.Contains(doc, "carol") || !strings.Contains(doc, `"requestedBy":"`+by+`"`) {
			t.Fatalf("requested_by %q, document %s", by, doc)
		}
		markers[by] = true
		e.must(404, "GET", "/v1/context/packages/"+id, "carol", nil)
		e.must(404, "POST", "/v1/context/packages/"+id+"/verify", "carol", nil)
		// HOST's own credential still verifies it
		e.must(200, "POST", "/v1/context/packages/"+id+"/verify", "hostsvc", nil)
	}
	if len(markers) != 1 {
		t.Fatalf("one request, one marker: %v", markers)
	}
	// the member's other conversation is untouched
	if got := e.must(200, "GET", "/v1/context/packages/"+idk, "carol", nil); got["redacted"] != false || got["digest"] != kept["digest"] {
		t.Fatalf("%v", got)
	}
	// another request gets another marker, and a repeat of the first changes nothing
	if st, _ := hostRedact(e, "hostsvc", map[string]any{"packageIds": []string{id1}, "runRefs": []string{}}); st != 200 {
		t.Fatal(st)
	}
	var by string
	if err := conn.QueryRow(context.Background(), `SELECT requested_by FROM context_packages WHERE id = $1`, id1).Scan(&by); err != nil || !markers[by] {
		t.Fatalf("a repeat changed the marker: %s %v", by, err)
	}
}

// Erasing an eraser keeps the four-eyes record of the erasures they handled: who asked and who approved is the processing record. Only
// the rows that are the subject's own deletes (they asked and approved) lose their name.
func TestH6ErasingAnEraserKeepsTheFourEyesRecordsOfOthers(t *testing.T) {
	e := h6Env(t)
	handled := e.purged(map[string]any{"ref": "order:none", "reason": "an erasure eli asked and eva approved"})
	if handled["requestedBy"] != "eli" || handled["approvedBy"] != "eva" {
		t.Fatalf("setup: %v", handled)
	}
	// eli is erased as a subject, asked by eva and approved by evo
	er := e.must(201, "POST", "/api/v1/erasures", "eva", map[string]any{"subject": "eli", "reason": "eli left"}, "Idempotency-Key", key())
	e.must(200, "POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "evo", nil)
	if _, err := e.store.Purge(context.Background(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var by, appr string
	if err := e.ownerConn().QueryRow(context.Background(), `SELECT requested_by, approved_by FROM erasures WHERE id = $1`, handled["erasureId"]).Scan(&by, &appr); err != nil {
		t.Fatal(err)
	}
	if by != "eli" || appr != "eva" {
		t.Fatalf("the four-eyes record of an erasure handled by others was changed: %s %s", by, appr)
	}
}

func TestH6TheSubjectCannotApproveTheirOwnErasure(t *testing.T) {
	e := h6Env(t)
	er := e.must(201, "POST", "/api/v1/erasures", "eva", map[string]any{"subject": "eli", "reason": "eli left"}, "Idempotency-Key", key())
	e.must(409, "POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "eli", nil)
	var status string
	if err := e.ownerConn().QueryRow(context.Background(), `SELECT status FROM erasures WHERE id = $1`, er["erasureId"]).Scan(&status); err != nil || status != "awaiting_approval" {
		t.Fatalf("%s %v", status, err)
	}
	e.must(200, "POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "evo", nil)
}

// HOST names the owner of the deleted thread: a package the member asked for and a package HOST asked for with the member's scope are both
// tied to no one afterwards; the response says which tenant answered.
func TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant(t *testing.T) {
	e := h6Env(t)
	e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:1", "subject", "carol", "Carol collects parcels at the harbour depot.", "internal", e.now))
	asMember := e.must(200, "POST", "/v1/context/resolve", "carol", map[string]any{"query": "harbour depot parcels", "purpose": "p"})
	asHost := e.must(200, "POST", "/v1/context/resolve", "hostsvc", map[string]any{"query": "harbour depot parcels", "purpose": "p", "scope": map[string]any{"kind": "subject", "id": "carol"}})
	st, out := hostRedact(e, "hostsvc", map[string]any{"subject": "carol", "packageIds": []string{asMember["packageId"].(string), asHost["packageId"].(string)}, "runRefs": []string{}})
	if st != 200 || out["tenant"] != e.tenantA {
		t.Fatalf("%d %v", st, out)
	}
	conn := e.ownerConn()
	for name, p := range map[string]map[string]any{"member-requested": asMember, "host-requested": asHost} {
		var by, doc string
		if err := conn.QueryRow(context.Background(), `SELECT requested_by, document FROM context_packages WHERE id = $1`, p["packageId"]).Scan(&by, &doc); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(by, "deleted-") || strings.Contains(doc, "carol") || strings.Contains(doc, "hostsvc") {
			t.Fatalf("%s: requested_by %q, document %s", name, by, doc)
		}
	}
	// another member's package that HOST was asked to redact keeps its requester: only the subject's and HOST's own are tied to the marker
	other := e.must(200, "POST", "/v1/context/resolve", "dan", map[string]any{"query": "parcels", "purpose": "p"})
	if st, out := hostRedact(e, "hostsvc", map[string]any{"subject": "carol", "packageIds": []string{other["packageId"].(string)}, "runRefs": []string{}}); st != 200 || resultOf(t, out, "packages", "id", other["packageId"].(string))["status"] != "redacted" {
		t.Fatalf("%d %v", st, out)
	}
	var by string
	if err := conn.QueryRow(context.Background(), `SELECT requested_by FROM context_packages WHERE id = $1`, other["packageId"]).Scan(&by); err != nil || by != "dan" {
		t.Fatalf("%s %v", by, err)
	}
	// the tenant is the token's
	e.tokens["hostsvcB"], _ = identityToken(e, "hostsvc", e.tenantB, "cmi-host", "cmi-writer")
	if st, out := hostRedact(e, "hostsvcB", map[string]any{"packageIds": []string{}, "runRefs": []string{"run:1"}}); st != 200 || out["tenant"] != e.tenantB {
		t.Fatalf("%d %v", st, out)
	}
	// a subject must be a string of reasonable size
	if st, _ := hostRedact(e, "hostsvc", map[string]any{"subject": strings.Repeat("x", 600), "packageIds": []string{}, "runRefs": []string{"run:1"}}); st != 422 {
		t.Fatalf("%d", st)
	}
}

func identityToken(e *env, name, tenant string, roles ...string) (string, error) {
	return identity.DevToken([]byte(devSecret), profile, name, tenant, roles, time.Hour)
}

// An eraser reads no content and HOST's service role opens nothing else: a token that holds only cmi-eraser, and one that holds only cmi-host,
// get 403 on every route of the router but their own. The route list is read from the router's source, so a route added without a role check
// fails this test.
func TestH6EraserAndHostOnlyTokensOpenNoRouteButTheirOwn(t *testing.T) {
	e := h6Env(t)
	files, err := filepath.Glob("../../internal/api/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("%v %v", files, err)
	}
	re := regexp.MustCompile(`mux\.Handle(?:Func)?\("([A-Z]+) ([^"]+)"`)
	type route struct{ method, path string }
	var routes []route
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			routes = append(routes, route{m[1], m[2]})
		}
	}
	if len(routes) < 60 {
		t.Fatalf("found only %d routes: %v", len(routes), routes)
	}
	open := map[string]bool{"GET /healthz": true, "GET /readyz": true, "GET /version": true}
	own := map[string]map[string]bool{
		"eli":      {"POST /api/v1/erasures": true, "GET /api/v1/erasures": true, "GET /api/v1/erasures/{id}": true, "POST /api/v1/erasures/{id}/approve": true},
		"hostonly": {"POST /internal/v1/hosts/redactions": true},
	}
	seen := map[string]bool{}
	for _, r := range routes {
		id := r.method + " " + r.path
		seen[id] = true
		path := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(r.path, "00000000-0000-4000-8000-000000000001")
		path = strings.TrimSuffix(path, "...")
		for who, mine := range own {
			if open[id] || mine[id] {
				continue
			}
			st, _, body := e.callBytes(r.method, path, who, "application/json", []byte("{}"))
			if st != 403 {
				t.Errorf("%s as %s: %d %.120s (an eraser-only or host-only token must get 403 here)", id, who, st, body)
			}
		}
	}
	for _, m := range own {
		for id := range m {
			if !seen[id] {
				t.Errorf("the route %s is not in the router", id)
			}
		}
	}
}

// A subject that cannot be a person is refused (422): empty, "(none)", the markers a redaction writes, control characters, too long.
func TestH6ReservedSubjectsAreRefused(t *testing.T) {
	e := h6Env(t)
	for _, bad := range []string{"   ", "(none)", "erased-1a2b3c4d", "deleted-1a2b3c4d", "a\x01b", "a\nb", strings.Repeat("x", 513)} {
		if st, out := e.call("POST", "/api/v1/erasures", "eli", map[string]any{"subject": bad, "reason": "x"}, "Idempotency-Key", key()); st != 422 {
			t.Errorf("erasure of %q: %d %v", bad, st, out)
		}
		if st, out := hostRedact(e, "hostsvc", map[string]any{"subject": bad, "packageIds": []string{}, "runRefs": []string{"run:1"}}); st != 422 {
			t.Errorf("HOST route with subject %q: %d %v", bad, st, out)
		}
	}
	e.must(201, "POST", "/api/v1/erasures", "eli", map[string]any{"subject": "an-ordinary-subject", "reason": "x"}, "Idempotency-Key", key())
}
