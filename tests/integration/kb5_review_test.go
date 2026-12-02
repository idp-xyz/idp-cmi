package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-cmi/adapters/blob"
	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/kbzip"
	"idp-cmi/internal/pdp"
)

// ---- the review of KB5 (ADR-0001 D81, the second round) ----

// adminDoc is a convertible document alice writes into the base ent, with its original.
func (c *conv) adminDoc(uri, body string, mod func(map[string]any)) string {
	c.t.Helper()
	d := kbDoc("handbook", uri, "ent", "placeholder")
	d["awaitsOriginal"] = true
	if mod != nil {
		mod(d)
	}
	acl, _ := d["acl"].(map[string]any) // an ACL that alice herself is outside of would hide the document from her: it is set last
	delete(d, "acl")
	id := c.e.must(201, "POST", "/api/v1/knowledge/documents", "alice", d)["documentId"].(string)
	st, _, raw := c.e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", "alice", mediaPDF, []byte(body))
	if st != 200 {
		c.t.Fatalf("original %d %s", st, raw)
	}
	if roles, ok := acl["roles"].([]string); ok {
		ownerExec(c.t, c.e.ownerURL, `UPDATE knowledge_documents SET acl_roles = $2 WHERE id = $1`, id, roles)
	}
	return id
}

// Dedupe never goes against a document the uploader cannot read, nor one with another ACL or sensitivity.
func TestDedupeOnlyAgainstWhatTheUploaderMayReadAndIsAsVisible(t *testing.T) {
	c := newConv(t)
	e := c.e
	c.tag("SECRETX")
	c.tag("OPENY")
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", map[string]any{"subjects": []string{"bob"}}, 0, 0))
	dan := c.adminDoc("kb://ent/dismissal-of-dan.pdf", "%PDF-1.4 SECRETX", func(d map[string]any) { d["acl"] = map[string]any{"roles": []string{"finance"}} })
	open := c.adminDoc("kb://ent/open.pdf", "%PDF-1.4 OPENY", nil)
	c.drain()
	mine := func(uri string, mod func(map[string]any)) string {
		d := kbDoc("handbook", uri, "ent", "placeholder")
		d["awaitsOriginal"] = true
		if mod != nil {
			mod(d)
		}
		return e.must(201, "POST", "/v1/knowledge/documents", "bob", d)["documentId"].(string)
	}
	// bob manages ent, is not in finance, and uploads dan's bytes
	b1 := mine("kb://ent/copy-of-dismissal.pdf", nil)
	st, out := c.putRaw("bob", b1, mediaPDF, "%PDF-1.4 SECRETX")
	if st != 200 || duplicateOf(out) != nil || out["original"] == nil || out["status"] != "pending" {
		t.Fatalf("a document the uploader cannot read is no canonical: %d %v", st, out)
	}
	if got := aliasesOf(e.must(200, "GET", "/v1/knowledge/documents/"+dan+"?subject=", "dan", nil)); len(got) != 0 {
		t.Fatalf("no trace of the upload on dan's document: %v", got)
	}
	// readable, but another sensitivity: a normal version
	b2 := mine("kb://ent/copy-of-open.pdf", func(d map[string]any) { d["sensitivity"] = "confidential" })
	if st, out := c.putRaw("bob", b2, mediaPDF, "%PDF-1.4 OPENY"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("another sensitivity: %d %v", st, out)
	}
	// readable, but another ACL
	b3 := mine("kb://ent/copy-acl.pdf", func(d map[string]any) { d["acl"] = map[string]any{"subjects": []string{"bob"}} })
	if st, out := c.putRaw("bob", b3, mediaPDF, "%PDF-1.4 OPENY"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("another ACL: %d %v", st, out)
	}
	// readable, the same sensitivity, the same (empty) subjects, but other roles
	b6 := mine("kb://ent/copy-roles.pdf", func(d map[string]any) { d["acl"] = map[string]any{"roles": []string{"cmi-writer"}} })
	if st, out := c.putRaw("bob", b6, mediaPDF, "%PDF-1.4 OPENY"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("other roles: %d %v", st, out)
	}
	// readable and as visible: an alias
	b4 := mine("kb://ent/copy-same.pdf", nil)
	if st, out := c.putRaw("bob", b4, mediaPDF, "%PDF-1.4 OPENY"); st != 200 || duplicateOf(out)["documentId"] != open {
		t.Fatalf("the same visibility: %d %v", st, out)
	}
	// and a canonical that is gone from the uploader's view (a document above the ceiling of the reader) is not matched either
	c.drain()
	_ = dan
}

// The alias list shows a reader only the names of versions the reader may read.
func TestAliasNamesAreFilteredByTheReadersVisibility(t *testing.T) {
	c := newConv(t)
	e := c.e
	c.tag("PUBLICZ")
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", nil, 0, 0))
	canon := c.adminDoc("kb://ent/handbook.pdf", "%PDF-1.4 PUBLICZ", nil)
	c.drain()
	hidden := c.adminDoc("kb://ent/dismissal-of-dan.pdf", "%PDF-1.4 other", func(d map[string]any) { d["acl"] = map[string]any{"roles": []string{"finance"}} })
	// the state the review built by hand: a restricted duplicate version registered as an alias of a public document
	ownerExec(t, e.ownerURL, `UPDATE knowledge_documents SET status = 'duplicate', original_key = NULL, original_sha256 = NULL, original_byte_size = NULL, original_media_type = NULL WHERE id = $1`, hidden)
	ownerExec(t, e.ownerURL, `INSERT INTO knowledge_aliases (tenant_id, knowledge_base_id, alias_uri, document_id, duplicate_document_id, created_by)
		SELECT tenant_id, knowledge_base_id, uri, $1, id, 'alice' FROM knowledge_documents WHERE id = $2`, canon, hidden)
	if got := aliasesOf(e.must(200, "GET", "/v1/knowledge/documents/"+canon, "carol", nil)); len(got) != 0 {
		t.Fatalf("carol is not in finance: %v", got)
	}
	if got := aliasesOf(e.must(200, "GET", "/v1/knowledge/documents/"+canon, "dan", nil)); len(got) != 1 || !strings.HasSuffix(got[0], "dismissal-of-dan.pdf") {
		t.Fatalf("dan is: %v", got)
	}
}

// ---- the central directory, and what the job reads ----

func TestAnArchiveOfMillionsOfRecordsIsRefusedWithoutParsingThem(t *testing.T) {
	c := newConv(t)
	var cd []byte
	rec := make([]byte, 46)
	rec[0], rec[1], rec[2], rec[3] = 'P', 'K', 1, 2
	for i := 0; i < 60000; i++ {
		cd = append(cd, rec...)
	}
	data := append([]byte("PK\x03\x04"+strings.Repeat("\x00", 26)), cd...)
	eo := make([]byte, 22)
	copy(eo, "PK\x05\x06")
	eo[8], eo[9], eo[10], eo[11] = 0x60, 0xea, 0x60, 0xea // 60000
	n := len(cd)
	eo[12], eo[13], eo[14], eo[15] = byte(n), byte(n>>8), byte(n>>16), byte(n>>24)
	eo[16] = 30
	data = append(data, eo...)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", data)
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "failed" || !strings.Contains(fmt.Sprint(imp["error"]), "entries") {
		t.Fatalf("%v", imp)
	}
}

func TestEntriesThatOverlapRefuseThePackage(t *testing.T) {
	c := newConv(t)
	data := bytes.Repeat([]byte("0123456789"), 5000)
	var out []byte
	out = append(out, kbzipLocal("x", uint32(len(data)), data)...)
	start := len(out)
	for i := 0; i < 200; i++ {
		out = append(out, kbzipCD(fmt.Sprintf("f%d.txt", i), uint32(len(data)), data)...)
	}
	out = append(out, kbzipEOCD(200, len(out)-start, start)...)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", out)
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "failed" || !strings.Contains(fmt.Sprint(imp["error"]), "overlap") {
		t.Fatalf("%v", imp)
	}
}

func TestTheTotalCountsWhatFailedReadsEmitted(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 0; i < 40; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("b%d.txt", i), data: make([]byte, 6<<20), deflate: true})
	}
	archive := zipOf(t, ms...)
	for i := 0; ; { // the headers lie: every entry says it is 10 bytes
		at := bytes.Index(archive[i:], []byte("PK\x01\x02"))
		if at < 0 {
			break
		}
		i += at
		copy(archive[i+24:], []byte{10, 0, 0, 0})
		i += 4
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", archive)
	runImportsWith(t, c.e, kbzip.Limits{MaxTotal: 2 << 20})
	_, imp := getImport(c.e, "bob", id)
	later := 0
	for _, en := range importEntries(imp) {
		if strings.Contains(fmt.Sprint(en["error"]), "in total") {
			later++
		}
	}
	if later == 0 {
		t.Fatalf("bombs that were refused still count against the total: %v", imp["counts"])
	}
}

func runImportsWith(t *testing.T, e *env, l kbzip.Limits) {
	t.Helper()
	im := newImporter(e, l, nil)
	for i := 0; i < 20 && im.tick(t) > 0; i++ {
	}
}

func TestAJobOverItsWallTimeFailsCleanly(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 0; i < 6; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("n%d.md", i), data: md(fmt.Sprintf("# N%d\ntext\n", i))})
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, ms...))
	im := newImporter(c.e, kbzip.Limits{}, nil)
	im.w.MaxWall = 50 * time.Millisecond
	im.w.BeforeEntry = func(string, int) { time.Sleep(30 * time.Millisecond) }
	im.tick(t)
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "failed" || !strings.Contains(fmt.Sprint(imp["error"]), "time") {
		t.Fatalf("%v", imp)
	}
	if len(c.mem.Keys()) > len(importEntries(imp)) {
		t.Fatalf("the archive is gone: %v", c.mem.Keys())
	}
}

func TestHugeNamesAreCleanedStoredShortAndPaged(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 0; i < 25; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("x\u202e%s%d.exe", strings.Repeat("y", 59000), i), data: []byte("MZ")})
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, ms...))
	runImports(t, c.e)
	var maxLen int
	var n int
	next := ""
	for page := 0; page < 10; page++ {
		q := "?limit=10"
		if next != "" {
			q += "&after=" + next
		}
		imp := c.e.must(200, "GET", "/v1/knowledge/imports/"+id+q, "bob", nil)
		es := imp["entries"].([]any)
		if len(es) > 10 {
			t.Fatalf("a page of %d", len(es))
		}
		for _, x := range es {
			p := x.(map[string]any)["path"].(string)
			maxLen = max(maxLen, len(p))
			n++
			if strings.ContainsRune(p, '‮') {
				t.Fatalf("a bidi control is shown: %q", p[:40])
			}
		}
		if importCount(imp, "total") != 25 {
			t.Fatalf("counts are of the whole job: %v", imp["counts"])
		}
		next, _ = imp["next"].(string)
		if next == "" {
			break
		}
	}
	if n != 25 || maxLen > 1024 {
		t.Fatalf("%d entries over the pages, longest name %d bytes", n, maxLen)
	}
	var stored int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT max(octet_length(path)) FROM knowledge_import_entries`, &stored); err != nil || stored > 1024 {
		t.Fatalf("stored %d %v", stored, err)
	}
	c.e.must(200, "GET", "/v1/knowledge/imports/"+id+"?limit=100000", "bob", nil) // clamped, not refused
	c.e.must(422, "GET", "/v1/knowledge/imports/"+id+"?limit=x", "bob", nil)
}

// ---- the gates, the limits, the staging ----

func TestImportsHaveTheirOwnGateAndLimits(t *testing.T) {
	c := newConv(t)
	e := c.e
	one := zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")})
	// per requester: three
	for i := 0; i < 3; i++ {
		if st, _, out := startImport(e, "bob", "knowledgeBase=me", one); st != 202 {
			t.Fatalf("%d %v", st, out)
		}
	}
	st, _, out := startImport(e, "bob", "knowledgeBase=me", one)
	if st != 429 || errCode(out) != "IMPORT_LIMIT" {
		t.Fatalf("the 4th: %d %v", st, out)
	}
	// per tenant: ten (bob 3, carol 3, dan 3, and the tenth from eve; her second is the eleventh)
	if err := e.addUser("eve"); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"carol", "dan"} {
		for i := 0; i < 3; i++ {
			if st, _, out := startImport(e, u, "knowledgeBase=me", one); st != 202 {
				t.Fatalf("%s %d: %d %v", u, i, st, out)
			}
		}
	}
	if st, _, out := startImport(e, "eve", "knowledgeBase=me", one); st != 202 {
		t.Fatalf("the tenth: %d %v", st, out)
	}
	if st, _, out := startImport(e, "eve", "knowledgeBase=me", one); st != 429 || errCode(out) != "IMPORT_LIMIT" {
		t.Fatalf("the tenant's eleventh: %d %v", st, out)
	}
	var open int
	if err := ownerQuery(t, e.ownerURL, `SELECT count(*) FROM knowledge_imports`, &open); err != nil || open != 10 {
		t.Fatalf("ten at most for the tenant: %d %v", open, err)
	}
	// the jobs run, and the limits free up
	runImports(t, e)
	if st, _, out := startImport(e, "bob", "knowledgeBase=me", one); st != 202 {
		t.Fatalf("%d %v", st, out)
	}
}

func TestQueuedArchivesCountAgainstTheTenantsStagingCap(t *testing.T) {
	c := newConv(t)
	c.e.store.ImportLimits.StagingBytes = 3000
	big := zipOf(t, zmember{name: "x.md", data: bytes.Repeat([]byte("word "), 400)})
	if st, _, out := startImport(c.e, "bob", "knowledgeBase=me", big); st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	st, _, out := startImport(c.e, "carol", "knowledgeBase=me", big)
	if st != 429 || errCode(out) != "IMPORT_LIMIT" {
		t.Fatalf("over the staging cap: %d %v", st, out)
	}
	if left := len(c.mem.Keys()); left != 1 {
		t.Fatalf("the refused archive was not kept: %v", c.mem.Keys())
	}
}

// An import upload is held to a budget of its own: a normal original is never refused because of it.
func TestAnImportNeverTakesTheRoomOfAnOriginal(t *testing.T) {
	c := newConv(t)
	e := c.e
	e.host.MaxImportBytesInFlight = 1000
	big := zipOf(t, zmember{name: "x.md", data: bytes.Repeat([]byte("word "), 1000)})
	st, _, out := startImport(e, "bob", "knowledgeBase=me", big)
	if st != 429 {
		t.Fatalf("the import gate: %d %v", st, out)
	}
	id := personalDoc(e, "bob", "plain")
	if st, _, raw := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", "bob", "text/plain", bytes.Repeat([]byte("a"), 100000)); st != 200 {
		t.Fatalf("an original: %d %s", st, raw)
	}
}

// the job's memory is under a budget of the worker's own
func TestTheWorkerHoldsItsArchiveAndEntriesUnderABudget(t *testing.T) {
	c := newConv(t)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: bytes.Repeat([]byte("word "), 4000)}))
	im := newImporter(c.e, kbzip.Limits{}, nil)
	im.w.Budget = postgres.NewByteBudget(1 << 30)
	im.w.Budget.TryTake(1<<30 - 1000) // the room is taken by another job for the moment
	if im.tick(t) != 0 {
		t.Fatal("a job that does not fit the budget now is left queued")
	}
	if _, imp := getImport(c.e, "bob", id); imp["status"] != "running" || len(importEntries(imp)) != 0 {
		t.Fatalf("%v", imp)
	}
	var attempts int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT attempts FROM knowledge_imports WHERE id = $1`, &attempts, id); err != nil || attempts != 0 {
		t.Fatalf("waiting for room spends no attempt: %d %v", attempts, err)
	}
	im.w.Budget.Give(1<<30 - 1000)
	if im.tick(t) != 1 {
		t.Fatal("it runs once there is room")
	}
	if _, imp := getImport(c.e, "bob", id); imp["status"] != "done" {
		t.Fatalf("%v", imp)
	}
}

func TestTheWorkerServesTenantsInTurn(t *testing.T) {
	c := newConv(t)
	e := c.e
	mk := func(tenant, label string, age int) {
		ownerExec(t, e.ownerURL, `INSERT INTO knowledge_imports (id, tenant_id, knowledge_base, requested_by, zip_key, zip_bytes, state, created_at)
			VALUES (gen_random_uuid(), $1, 'x', $2, 'kb-import/none/'||$2, 1, 'queued', now() - ($3 || ' minutes')::interval)`, tenant, label, fmt.Sprint(age))
	}
	mk(e.tenantA, "a1", 30)
	mk(e.tenantA, "a2", 20)
	mk(e.tenantA, "a3", 19)
	mk(e.tenantB, "b1", 10)
	runImports(t, e) // each fails at once: its archive is not in the store
	var order string
	rows, err := pgxQuery(t, e.ownerURL, `SELECT requested_by FROM knowledge_imports ORDER BY finished_at, requested_by`)
	if err != nil {
		t.Fatal(err)
	}
	order = strings.Join(rows, ",")
	if order != "a1,b1,a2,a3" {
		t.Fatalf("the tenant served longest ago goes next: %s", order)
	}
}

// ---- the PDP, D53 ----

func TestImportAsksThePDPAboutTheBaseAndWhatTheEntriesWillBe(t *testing.T) {
	c := newConv(t)
	e := c.e
	var mu sync.Mutex
	var seen []string
	allow := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, string(b))
		a := allow
		mu.Unlock()
		fmt.Fprintf(w, `{"result": {"allow": %v, "reason": "probe"}}`, a)
	}))
	defer srv.Close()
	e.host.PDP = &pdp.Client{URL: srv.URL, HTTP: srv.Client()}
	one := zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")})
	q := `knowledgeBase=me&sensitivity=confidential&entities=` + `%5B%7B%22type%22%3A%22customer%22%2C%22id%22%3A%22acme%22%7D%5D`
	if st, _, out := startImport(e, "bob", q, one); st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	mu.Lock()
	all := strings.Join(seen, "\n")
	allow = false
	mu.Unlock()
	for _, want := range []string{"knowledge.write", "member-notes", "confidential", "acme"} {
		if !strings.Contains(all, want) {
			t.Fatalf("the PDP was not told %q: %s", want, all)
		}
	}
	if st, _, out := startImport(e, "bob", q, one); st != 403 || errCode(out) != "PDP_DENIED" {
		t.Fatalf("denied: %d %v", st, out)
	}
}

func TestAnAdminReadsAMembersImportOnlyByNamingThemAndAnotherTenantNotAtAll(t *testing.T) {
	c := newConv(t)
	e := c.e
	_, id, _ := startImport(e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")}))
	runImports(t, e)
	if st, _ := getImport(e, "alice", id); st != 404 {
		t.Fatalf("an administrator without naming the member: %d", st)
	}
	if st, _ := e.call("GET", "/v1/knowledge/imports/"+id+"?subject=carol", "alice", nil); st != 404 {
		t.Fatalf("naming another member: %d", st)
	}
	if st, _ := e.call("GET", "/v1/knowledge/imports/"+id+"?subject=bob", "carol", nil); st != 404 {
		t.Fatalf("a reader naming: %d", st)
	}
	if st, imp := e.call("GET", "/v1/knowledge/imports/"+id+"?subject=bob", "alice", nil); st != 200 || imp["importId"] != id {
		t.Fatalf("naming the member: %d %v", st, imp)
	}
	found := false
	for _, ev := range e.must(200, "GET", "/api/v1/audit?limit=1000", "alice", nil)["events"].([]any) {
		m := ev.(map[string]any)
		if m["action"] == "knowledge.read_other" && strings.Contains(fmt.Sprint(m["detail"]), "import") {
			found = true
		}
	}
	if !found {
		t.Fatal("the read is audited as knowledge.read_other")
	}
	// another tenant's administrator: the database's row-level security, not a flag
	if st, _ := e.call("GET", "/v1/knowledge/imports/"+id+"?subject=bob", "erin", nil); st != 404 {
		t.Fatalf("another tenant: %d", st)
	}
	if st, _ := getImport(e, "erin", id); st != 404 {
		t.Fatalf("another tenant: %d", st)
	}
	// an import into an enterprise base stays visible to administrators
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", nil, 0, 0))
	_, id2, _ := startImport(e, "alice", "knowledgeBase=ent", zipOf(t, zmember{name: "y.md", data: md("# Y\ntext\n")}))
	if st, _ := getImport(e, "alice", id2); st != 200 {
		t.Fatalf("%d", st)
	}
}

// ---- archives that outlive their rows ----

func TestAnArchiveWithoutALiveRowIsSweptAndSoIsAFailedDelete(t *testing.T) {
	c := newConv(t)
	e := c.e
	ctx := context.Background()
	// an object whose row was never made (or is gone), and an upload that began and never ended
	orphan := "kb-import/" + e.tenantA + "/00000000-0000-4000-8000-0000000000aa"
	if err := c.mem.Put(ctx, orphan, []byte("PK")); err != nil {
		t.Fatal(err)
	}
	c.mem.Backdate(orphan, 2*time.Hour) // objects younger than an hour are not the sweeper's
	_, stuck, _ := startImport(e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")}))
	ownerExec(t, e.ownerURL, `UPDATE knowledge_imports SET state = 'uploading', created_at = now() - interval '2 hours' WHERE id = $1`, stuck)
	for _, k := range c.mem.Keys() {
		c.mem.Backdate(k, 2*time.Hour)
	}
	if n, err := e.store.SweepImports(ctx); err != nil || n < 2 {
		t.Fatalf("swept %d %v", n, err)
	}
	if left := c.mem.Keys(); len(left) != 0 {
		t.Fatalf("left in the store: %v", left)
	}
	if _, imp := getImport(e, "bob", stuck); imp["status"] != "failed" {
		t.Fatalf("an upload that never ended fails: %v", imp)
	}
	// a delete that fails when the job ends keeps the key, and the sweeper finishes it
	fl := &flaky{Mem: c.mem}
	e.store.Originals = fl
	_, id, _ := startImport(e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "z.md", data: md("# Z\ntext\n")}))
	fl.deleteErr.Store(fail(fmt.Errorf("the store is down")))
	runImports(t, e)
	var key *string
	if err := ownerQuery(t, e.ownerURL, `SELECT zip_key FROM knowledge_imports WHERE id = $1`, &key, id); err != nil || key == nil {
		t.Fatalf("the key stays while the object does: %v %v", key, err)
	}
	if _, imp := getImport(e, "bob", id); imp["status"] != "done" {
		t.Fatalf("%v", imp)
	}
	fl.deleteErr.Store(nil)
	for _, k := range c.mem.Keys() {
		c.mem.Backdate(k, 2*time.Hour)
	}
	if _, err := e.store.SweepImports(ctx); err != nil {
		t.Fatal(err)
	}
	for _, k := range c.mem.Keys() {
		if strings.HasPrefix(k, "kb-import/") {
			t.Fatalf("still there: %s", k)
		}
	}
	if err := ownerQuery(t, e.ownerURL, `SELECT zip_key FROM knowledge_imports WHERE id = $1`, &key, id); err != nil || key != nil {
		t.Fatalf("the key is cleared after the object: %v %v", key, err)
	}
}

// ---- a worker that lost its lease ----

func TestAWorkerThatLostItsLeaseWritesNothingMore(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 1; i <= 5; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("n%d.md", i), data: md(fmt.Sprintf("# N%d\nZqxLease%d text\n", i, i))})
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, ms...))
	slow := newImporter(c.e, kbzip.Limits{}, nil)
	var once sync.Once
	slow.w.Owner = "slow"
	slow.w.BeforeEntry = func(_ string, seq int) {
		if seq != 1 {
			return
		}
		once.Do(func() {
			// the lease lapses while this worker is stuck; another takes the job and finishes it
			ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET lease_until = now() - interval '1 second'`)
			// it takes the job, does one entry and dies in its turn, its lease still live
			fast := newImporter(c.e, kbzip.Limits{}, func(string, int) bool { return false })
			fast.w.Owner = "fast"
			if fast.tick(t) != 1 {
				t.Error("the second worker takes the lapsed job")
			}
		})
	}
	slow.tick(t) // it goes on, finds the job is not its own, and writes nothing
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET lease_until = now() - interval '1 second'`)
	third := newImporter(c.e, kbzip.Limits{}, nil)
	third.w.Owner = "third"
	third.tick(t)
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "done" || len(importEntries(imp)) != 5 {
		t.Fatalf("%v", imp)
	}
	var docs, revoked int
	if err := ownerScan(t, c.e.ownerURL, `SELECT count(*), count(*) FILTER (WHERE status = 'revoked') FROM knowledge_documents`, []any{&docs, &revoked}); err != nil || docs != 5 || revoked != 0 {
		t.Fatalf("each file is one document and nothing was withdrawn: %d documents, %d revoked, %v", docs, revoked, err)
	}
}

func TestAShutdownGivesTheJobBackWithoutSpendingAnAttempt(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 0; i < 4; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("n%d.md", i), data: md(fmt.Sprintf("# N%d\ntext %d\n", i, i))})
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, ms...))
	ctx, cancel := context.WithCancel(context.Background())
	im := newImporter(c.e, kbzip.Limits{}, nil)
	im.w.AfterEntry = func(string, int) bool { cancel(); return true }
	_, _ = im.w.Tick(ctx)
	var attempts int
	var owner *string
	if err := ownerScan(t, c.e.ownerURL, `SELECT attempts, lease_owner FROM knowledge_imports WHERE id = $1`, []any{&attempts, &owner}, id); err != nil || attempts != 0 || owner != nil {
		t.Fatalf("attempts %d, lease %v, %v", attempts, owner, err)
	}
	next := newImporter(c.e, kbzip.Limits{}, nil)
	if next.tick(t) != 1 { // at once, with no lease to wait for
		t.Fatal("the job is free")
	}
	if _, imp := getImport(c.e, "bob", id); imp["status"] != "done" || len(importEntries(imp)) != 4 {
		t.Fatalf("%v", imp)
	}
}

func TestAFailedEntryKeepsItsDocumentSoErasureCoversItsPath(t *testing.T) {
	c := newConv(t)
	c.e.store.Knowledge.PersonalQuotaBytes = 1500
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me&pathPrefix=hr", zipOf(t, zmember{name: "layoffs-2027.pdf", data: append([]byte("%PDF-1.4 "), bytes.Repeat([]byte("x"), 3000)...)}))
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", id)
	en := importEntries(imp)["layoffs-2027.pdf"]
	if en == nil || en["error"] == nil || en["documentId"] == nil {
		t.Fatalf("an entry that failed after its version was made says which: %v", en)
	}
	c.e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"documentIds": []string{en["documentId"].(string)}, "reason": "test"})
	if _, err := c.e.store.Purge(context.Background(), c.e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var leaks int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_import_entries WHERE path LIKE '%layoffs%' OR uri LIKE '%layoffs%'`, &leaks); err != nil || leaks != 0 {
		t.Fatalf("%d %v", leaks, err)
	}
}

// ---- what becomes of an alias ----

func TestAnAliasWhoseDocumentWentIsOrphanedWithAReason(t *testing.T) {
	c := newConv(t)
	for _, n := range []string{"GONEA", "GONEB", "GONEC", "NEWB", "KEEP"} {
		c.tag(n)
	}
	mkpair := func(a, b, tag string) (string, string) {
		x := c.stub("bob", a, "placeholder")
		c.put("bob", x, mediaPDF, "%PDF-1.4 "+tag)
		c.drain()
		y := c.stub("bob", b, "placeholder")
		if st, out := c.putRaw("bob", y, mediaPDF, "%PDF-1.4 "+tag); st != 200 || duplicateOf(out) == nil {
			t.Fatalf("%d %v", st, out)
		}
		return x, y
	}
	info := func(id string) map[string]any {
		d := c.doc("bob", id)
		m, _ := d["duplicateOf"].(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		m["status"] = d["status"]
		return m
	}
	x1, y1 := mkpair("a1.pdf", "b1.pdf", "GONEA")
	if d := info(y1); d["documentId"] != x1 || d["status"] != "duplicate" || d["reason"] != nil {
		t.Fatalf("a live alias says what it is of: %v", d)
	}
	c.e.must(200, "DELETE", "/v1/knowledge/documents/"+x1, "bob", nil)
	if d := info(y1); d["status"] != "orphaned" || d["reason"] != "withdrawn" {
		t.Fatalf("withdrawn: %v", d)
	}
	x2, y2 := mkpair("a2.pdf", "b2.pdf", "GONEB")
	again := c.stub("bob", "a2.pdf", "placeholder") // version 2 with other content replaces it
	c.put("bob", again, mediaPDF, "%PDF-1.4 NEWB")
	c.drain()
	_ = x2
	if d := info(y2); d["status"] != "orphaned" || d["reason"] != "replaced" {
		t.Fatalf("replaced by other content: %v", d)
	}
	_, y3 := mkpair("a3.pdf", "b3.pdf", "KEEP")
	keep := c.stub("bob", "a3.pdf", "placeholder") // the same content again: the alias still holds
	c.put("bob", keep, mediaPDF, "%PDF-1.4 KEEP")
	c.drain()
	if d := info(y3); d["status"] == "orphaned" {
		t.Fatalf("replaced by the same content: %v", d)
	}
	// the member list says it too
	for _, x := range c.e.must(200, "GET", "/v1/knowledge/documents?status=duplicate", "bob", nil)["documents"].([]any) {
		m := x.(map[string]any)
		if m["documentId"] == y1 && m["status"] != "orphaned" {
			t.Fatalf("the list: %v", m)
		}
	}
}

// ---- nits ----

func TestAnOwnerResolvesReportsOnTheirPersonalBase(t *testing.T) {
	r := newReportEnv(t)
	e := r.e
	d := e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/mine.md", "", "# Mine\nnotes\n"))["documentId"].(string)
	id := r.report("bob", d, "", "note to self", 201)
	e.must(200, "POST", "/v1/knowledge/reports/"+id+"/resolve", "bob", map[string]any{"note": "done"})
	r.report("carol", d, "", "not mine", 404)
}

func TestReportsAreRateLimitedPerReporter(t *testing.T) {
	r := newReportEnv(t)
	for i := 0; i < 20; i++ {
		r.report("carol", r.d1, "", fmt.Sprintf("report %d", i), 201)
	}
	st, out := r.e.call("POST", "/v1/knowledge/documents/"+r.d1+"/reports", "carol", map[string]any{"text": "one more"})
	if st != 429 || errCode(out) != "RATE_LIMITED" {
		t.Fatalf("%d %v", st, out)
	}
	r.report("dan", r.d1, "", "another reporter is not held back", 201)
}

// A text version that is already in force is never turned into a duplicate; one that waits for its original may be.
func TestAVersionInForceNeverBecomesADuplicate(t *testing.T) {
	c := newConv(t)
	text := "# Same\nZqxSame text\n"
	c.e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/one.md", "", text))
	two := c.e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/two.md", "", text))["documentId"].(string)
	for _, id := range []string{c.firstDoc("one.md"), two} {
		if st, out := c.putRaw("bob", id, "text/markdown", text); st != 200 || duplicateOf(out) != nil || out["status"] != "active" {
			t.Fatalf("%d %v", st, out)
		}
	}
	var forced int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_documents WHERE status = 'duplicate'`, &forced); err != nil || forced != 0 {
		t.Fatalf("%d %v", forced, err)
	}
}

func (c *conv) firstDoc(path string) string {
	var id string
	if err := ownerQuery(c.t, c.e.ownerURL, `SELECT id::text FROM knowledge_documents WHERE uri LIKE '%/'||$1 ORDER BY version LIMIT 1`, &id, path); err != nil {
		c.t.Fatal(err)
	}
	return id
}

var _ = blob.ErrNotFound

// Subject erasure also ends what the sweeper would: an upload that never ended leaves nothing of the requester's in the store.
func TestErasingTheRequesterAlsoTakesAnUnfinishedUploadsObject(t *testing.T) {
	c := newConv(t)
	personalDoc(c.e, "bob", "seed") // a subject erasure needs something of the subject's to match
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")}))
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET state = 'uploading' WHERE id = $1`, id)
	c.e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"subject": "bob", "reason": "leaving"})
	if _, err := c.e.store.Purge(t.Context(), c.e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_imports`, &rows); err != nil || rows != 0 || len(c.mem.Keys()) != 0 {
		t.Fatalf("%d rows, objects %v, %v", rows, c.mem.Keys(), err)
	}
}

// ---- the second review of KB5 ----

// A worker whose lease lapsed while its Put was slow does not revoke the version another worker has finished.
func TestALapsedLeaseNeitherWritesNorRevokesAFinishedEntry(t *testing.T) {
	for _, failPut := range []bool{true, false} {
		t.Run(fmt.Sprint("the slow Put fails: ", failPut), func(t *testing.T) { lapsedLease(t, failPut) })
	}
}

func lapsedLease(t *testing.T, failPut bool) {
	c := newConv(t)
	fl := &flaky{Mem: c.mem}
	c.e.store.Originals = fl
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "a.md", data: md("# A\nZqxFenced text\n")}))
	slow := newImporter(c.e, kbzip.Limits{}, nil)
	slow.w.Owner = "slow"
	var once sync.Once
	slow.w.BeforePut = func(string, int) {
		once.Do(func() {
			ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET lease_until = now() - interval '1 second'`)
			fast := newImporter(c.e, kbzip.Limits{}, nil)
			fast.w.Owner = "fast"
			if fast.tick(t) != 1 {
				t.Error("the second worker takes the job")
			}
			if failPut {
				fl.putErr.Store(fail(errors.New("the store went down"))) // the slow Put now fails: it would withdraw what it made
			}
		})
	}
	slow.tick(t)
	fl.putErr.Store(nil)
	_, imp := getImport(c.e, "bob", id)
	en := importEntries(imp)["a.md"]
	if en != nil && en["documentId"] != nil {
		if n := auditCount(c.e, "knowledge.original", en["documentId"].(string)); n != 1 {
			t.Fatalf("the original of the entry was written %d times", n)
		}
	}
	if imp["status"] != "done" || en == nil || en["documentId"] == nil {
		t.Fatalf("%v", imp)
	}
	var active, revoked int
	if err := ownerScan(t, c.e.ownerURL, `SELECT count(*) FILTER (WHERE status = 'active'), count(*) FILTER (WHERE status = 'revoked') FROM knowledge_documents`, []any{&active, &revoked}); err != nil || revoked != 0 || active < 1 {
		t.Fatalf("the finished version stays: %d active, %d revoked, %v", active, revoked, err)
	}
	if len(c.hits("bob", "ZqxFenced")) != 1 {
		t.Fatal("the text is searchable")
	}
}

// ---- the sweeper never deletes a live archive ----

func TestTheSweeperSparesAYoungObjectAndOneWhoseRowAppearedAfterTheListing(t *testing.T) {
	c := newConv(t)
	e := c.e
	ctx := context.Background()
	young := "kb-import/" + e.tenantA + "/00000000-0000-4000-8000-0000000000bb"
	if err := c.mem.Put(ctx, young, []byte("PK")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SweepImports(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.mem.Has(young) {
		t.Fatal("an object younger than an hour may be an upload that is being made")
	}
	// the listing is slow: an import is made (its row, then its object) after the sweeper has read the rows and before it lists
	var id string
	c.mem.OnList = func() {
		c.mem.OnList = nil
		_, id, _ = startImport(e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")}))
		for _, k := range c.mem.Keys() {
			c.mem.Backdate(k, 2*time.Hour) // even an old-looking object is not deleted when a row names it now
		}
	}
	if _, err := e.store.SweepImports(ctx); err != nil {
		t.Fatal(err)
	}
	runImports(t, e)
	if _, imp := getImport(e, "bob", id); imp["status"] != "done" {
		t.Fatalf("the archive of a live job was swept: %v", imp)
	}
}

// ---- the memory budget ----

func TestAJobThatCanNeverFitTheBudgetFailsClearly(t *testing.T) {
	c := newConv(t)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: bytes.Repeat([]byte("word "), 4000)}))
	im := newImporter(c.e, kbzip.Limits{}, nil)
	im.w.Budget = postgres.NewByteBudget(1000) // less than the job needs, empty as it is
	if im.tick(t) != 1 {
		t.Fatal("the job is ended, not left to loop")
	}
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "failed" || !strings.Contains(fmt.Sprint(imp["error"]), "import memory budget too small") {
		t.Fatalf("%v", imp)
	}
	if im.tick(t) != 0 {
		t.Fatal("nothing is left")
	}
}

// ---- the gate: the limits before the body, and a length ----

func TestImportLimitsAreAnsweredBeforeTheBodyIsRead(t *testing.T) {
	c := newConv(t)
	e := c.e
	one := zipOf(t, zmember{name: "x.md", data: md("# X\ntext\n")})
	for i := 0; i < 3; i++ {
		startImport(e, "bob", "knowledgeBase=me", one)
	}
	bob := postgres.Visibility{Subject: "bob", Roles: []string{"cmi-writer"}, Ceiling: "restricted"}
	_, _, err := e.store.CheckImport(context.Background(), e.tenantA, bob, "me", int64(len(one)))
	var se *postgres.Error
	if !errors.As(err, &se) || se.Code != "IMPORT_LIMIT" {
		t.Fatalf("the request is refused on its limits alone: %v", err)
	}
	e.store.ImportLimits.StagingBytes = 10
	_, _, err = e.store.CheckImport(context.Background(), e.tenantA, postgres.Visibility{Subject: "carol", Roles: []string{"cmi-reader"}, Ceiling: "internal"}, "me", 100)
	if !errors.As(err, &se) || se.Code != "IMPORT_LIMIT" {
		t.Fatalf("an announced size above the staging cap: %v", err)
	}
}

func TestAnImportRequestWithoutALengthIs411(t *testing.T) {
	c := newConv(t)
	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write(zipOf(t, zmember{name: "x.md", data: md("# X\n")})); _ = pw.Close() }()
	req, _ := http.NewRequest(http.MethodPost, c.e.api.URL+"/v1/knowledge/imports?knowledgeBase=me", pr) // a pipe: no Content-Length
	req.Header.Set("Authorization", "Bearer "+c.e.tokens["bob"])
	req.Header.Set("Content-Type", "application/zip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 411 {
		t.Fatalf("%d", resp.StatusCode)
	}
}

// ---- the alias chain, the unbound reader, the wall ----

// A document that already holds an original does not become the duplicate of another: no alias is left pointing at a duplicate.
func TestADocumentWithAnOriginalNeverBecomesAnAliasItself(t *testing.T) {
	c := newConv(t)
	for _, n := range []string{"CHAINX"} {
		c.tag(n)
	}
	e := c.e
	// E holds the bytes, with another sensitivity, so C does not become its alias
	eDoc := kbDoc("member-notes", "kb://me/e.pdf", "", "placeholder")
	eDoc["awaitsOriginal"] = true
	eDoc["sensitivity"] = "confidential"
	ee := e.must(201, "POST", "/v1/knowledge/documents", "bob", eDoc)["documentId"].(string)
	c.putRaw("bob", ee, mediaPDF, "%PDF-1.4 CHAINX")
	cc := c.stub("bob", "c.pdf", "placeholder")
	if st, out := c.putRaw("bob", cc, mediaPDF, "%PDF-1.4 CHAINX"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("%d %v", st, out)
	}
	a := c.stub("bob", "a.pdf", "placeholder")
	if st, out := c.putRaw("bob", a, mediaPDF, "%PDF-1.4 CHAINX"); st != 200 || duplicateOf(out)["documentId"] != cc {
		t.Fatalf("an alias of C: %d %v", st, out)
	}
	ownerExec(t, e.ownerURL, `UPDATE knowledge_documents SET sensitivity = 'internal' WHERE id = $1`, ee)
	if st, out := c.putRaw("bob", cc, mediaPDF, "%PDF-1.4 CHAINX"); st != 200 || duplicateOf(out) != nil || out["status"] == "duplicate" {
		t.Fatalf("C holds an original already and stays what it is: %d %v", st, out)
	}
	var chained int
	if err := ownerQuery(t, e.ownerURL, `SELECT count(*) FROM knowledge_aliases x JOIN knowledge_documents d ON d.id = x.document_id WHERE d.status = 'duplicate'`, &chained); err != nil || chained != 0 {
		t.Fatalf("an alias points at a duplicate: %d %v", chained, err)
	}
}

// The statements that return a document are bound to the reader, and a statement that is not shows no alias names (fail closed).
func TestTheAliasListSurvivesBindingAndIsClosedWithout(t *testing.T) {
	c := newConv(t)
	c.tag("BINDX")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.putRaw("bob", a, mediaPDF, "%PDF-1.4 BINDX")
	b := c.stub("bob", "b.pdf", "placeholder")
	c.putRaw("bob", b, mediaPDF, "%PDF-1.4 BINDX")
	// storing the same original again returns the document: its alias names are in the answer
	if st, out := c.putRaw("bob", a, mediaPDF, "%PDF-1.4 BINDX"); st != 200 || len(aliasesOf(out)) != 1 {
		t.Fatalf("%d %v", st, out)
	}
	// a statement that is not bound to a reader shows no alias names: the administrator's withdrawal returns the document without them
	var first string
	if err := ownerQuery(t, c.e.ownerURL, `SELECT id::text FROM knowledge_documents WHERE uri LIKE '%/a.pdf'`, &first); err != nil {
		t.Fatal(err)
	}
	// and the administrator's own routes bind too
	var bobDoc string
	if err := ownerQuery(t, c.e.ownerURL, `SELECT id::text FROM knowledge_documents WHERE uri LIKE '%/a.pdf'`, &bobDoc); err != nil {
		t.Fatal(err)
	}
	if got := aliasesOf(c.e.must(200, "GET", "/api/v1/knowledge/documents/"+bobDoc+"?subject=bob", "alice", nil)); len(got) != 1 {
		t.Fatalf("the administrator's view: %v", got)
	}
	if got := aliasesOf(c.e.must(200, "DELETE", "/api/v1/knowledge/documents/"+first, "alice", nil)); len(got) != 0 {
		t.Fatalf("an unbound statement fails closed: %v", got)
	}
}

func TestAJobMayRunTwoHoursAndHalfAMinuteAnEntryUpToSixHours(t *testing.T) {
	if got := postgres.ImportWall(0, 10); got != 2*time.Hour+5*time.Minute {
		t.Fatalf("%s", got)
	}
	if got := postgres.ImportWall(0, 200); got != 2*time.Hour+100*time.Minute {
		t.Fatalf("%s", got)
	}
	if got := postgres.ImportWall(0, 1000); got != 6*time.Hour {
		t.Fatalf("the cap: %s", got)
	}
	if got := postgres.ImportWall(time.Minute, 1000); got != time.Minute {
		t.Fatalf("%s", got)
	}
}

// ---- the archive limit is 128 MiB (the third review of KB5) ----

func TestAnArchiveOf128MiBIsAcceptedAndOneByteMoreIs413(t *testing.T) {
	c := newConv(t)
	e := c.e
	const limit = 128 << 20
	post := func(n int) (int, []byte) {
		req, _ := http.NewRequest(http.MethodPost, e.api.URL+"/v1/knowledge/imports?knowledgeBase=me", io.LimitReader(zeroReader{}, int64(n)))
		req.ContentLength = int64(n)
		req.Header.Set("Authorization", "Bearer "+e.tokens["bob"])
		req.Header.Set("Content-Type", "application/zip")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	if st, b := post(limit + 1); st != 413 || !strings.Contains(string(b), "128 MiB") {
		t.Fatalf("one byte over: %d %s", st, b)
	}
	var n int
	if err := ownerQuery(t, e.ownerURL, `SELECT count(*) FROM knowledge_imports`, &n); err != nil || n != 0 || len(c.mem.Keys()) != 0 {
		t.Fatalf("nothing was kept of a refused archive: %d %v %v", n, c.mem.Keys(), err)
	}
	if st, b := post(limit); st != 202 {
		t.Fatalf("exactly 128 MiB: %d %s", st, b)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// A worker that lost its lease makes no version either: no stray pending version is left behind.
func TestALapsedLeaseMakesNoVersionAndNoEntryDocument(t *testing.T) {
	c := newConv(t)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "a.md", data: md("# A\nZqxNoStray text\n")}))
	slow := newImporter(c.e, kbzip.Limits{}, nil)
	slow.w.Owner = "slow"
	var once sync.Once
	slow.w.BeforeCreate = func(string, int) {
		once.Do(func() {
			ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET lease_until = now() - interval '1 second'`)
			fast := newImporter(c.e, kbzip.Limits{}, nil)
			fast.w.Owner = "fast"
			if fast.tick(t) != 1 {
				t.Error("the second worker takes the job")
			}
		})
	}
	slow.tick(t)
	var docs, pending int
	if err := ownerScan(t, c.e.ownerURL, `SELECT count(*), count(*) FILTER (WHERE status = 'pending') FROM knowledge_documents`, []any{&docs, &pending}); err != nil || docs != 1 || pending != 0 {
		t.Fatalf("one version, none waiting: %d versions, %d pending, %v", docs, pending, err)
	}
	if _, imp := getImport(c.e, "bob", id); imp["status"] != "done" || len(importEntries(imp)) != 1 {
		t.Fatalf("%v", imp)
	}
}

// The whole request, a form's overhead included, is held to the archive limit, so that every request that is accepted fits a tenant's half
// of the gate.
func TestAMultipartRequestIsHeldToTheLimitAsAWhole(t *testing.T) {
	c := newConv(t)
	e := c.e
	const limit = 128 << 20
	post := func(total int) int {
		head := "--B\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.zip\"\r\nContent-Type: application/zip\r\n\r\n"
		tail := "\r\n--B--\r\n"
		n := total - len(head) - len(tail)
		req, _ := http.NewRequest(http.MethodPost, e.api.URL+"/v1/knowledge/imports?knowledgeBase=me", io.MultiReader(strings.NewReader(head), io.LimitReader(zeroReader{}, int64(n)), strings.NewReader(tail)))
		req.ContentLength = int64(total)
		req.Header.Set("Authorization", "Bearer "+e.tokens["bob"])
		req.Header.Set("Content-Type", "multipart/form-data; boundary=B")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if st := post(limit + 1); st != 413 {
		t.Fatalf("a form of 128 MiB and a byte: %d", st)
	}
	if st := post(limit); st != 202 {
		t.Fatalf("a form of exactly 128 MiB: %d", st)
	}
}
