package integration

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// reportEnv is a tenant base "ent" managed by mgr, a document d1 everyone reads (owner dan) and a document d2 only finance reads (owner carol).
type reportEnv struct {
	e      *env
	d1, d2 string
}

func newReportEnv(t *testing.T) *reportEnv {
	t.Helper()
	e := newEnv(t)
	kbSources(e)
	for _, u := range []string{"mgr", "eve"} {
		if err := e.addUser(u); err != nil {
			t.Fatal(err)
		}
	}
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", map[string]any{"subjects": []string{"mgr"}}, 0, 0))
	one := kbDoc("handbook", "kb://ent/policy.md", "ent", "# Policy\nThe rate is 5 euro.\n")
	one["owner"] = "dan"
	two := kbDoc("handbook", "kb://ent/finance.md", "ent", "# Finance\nMargins are 12 percent.\n")
	two["owner"] = "carol"
	two["acl"] = map[string]any{"roles": []string{"finance"}}
	return &reportEnv{e: e,
		d1: e.must(201, "POST", "/api/v1/knowledge/documents", "alice", one)["documentId"].(string),
		d2: e.must(201, "POST", "/api/v1/knowledge/documents", "alice", two)["documentId"].(string)}
}

func (r *reportEnv) report(who, doc, where, text string, want int) string {
	r.e.t.Helper()
	out := r.e.must(want, "POST", "/v1/knowledge/documents/"+doc+"/reports", who, map[string]any{"where": where, "text": text})
	id, _ := out["reportId"].(string)
	return id
}

// seen lists the report ids who sees for the query.
func (r *reportEnv) seen(who, query string) []string {
	r.e.t.Helper()
	var ids []string
	for _, x := range r.e.must(200, "GET", "/v1/knowledge/reports"+query, who, nil)["reports"].([]any) {
		ids = append(ids, x.(map[string]any)["reportId"].(string))
	}
	sort.Strings(ids)
	return ids
}

func sorted(ids ...string) []string {
	sort.Strings(ids)
	return ids
}

func TestReportsAreSeenByTheRolesThatMaySeeThem(t *testing.T) {
	r := newReportEnv(t)
	e := r.e
	r1 := r.report("carol", r.d1, "p. 3", "The rate in section two is out of date. ZqxReportText", 201)
	rbig := r.report("carol", r.d1, strings.Repeat("w", 1000), strings.Repeat("t", 2000), 201)
	r.report("carol", r.d1, "", strings.Repeat("t", 2001), 422)
	r.report("carol", r.d1, strings.Repeat("w", 1001), "text", 422)
	r.report("carol", r.d1, "", "   ", 422)
	r.report("carol", r.d1, "", "", 422)
	r.report("eve", r.d2, "", "I cannot see this document", 404)
	r.report("carol", "00000000-0000-4000-8000-000000000000", "", "no such document", 404)
	r2 := r.report("dan", r.d2, "table 1", "The margin is wrong", 201)
	e.must(401, "POST", "/v1/knowledge/documents/"+r.d1+"/reports", "nobody", map[string]any{"text": "x"})

	got := e.must(200, "GET", "/v1/knowledge/reports", "carol", nil)["reports"].([]any)
	var first map[string]any
	for _, x := range got {
		if m := x.(map[string]any); m["reportId"] == r1 {
			first = m
		}
	}
	if first == nil || first["documentId"] != r.d1 || first["uri"] != "kb://ent/policy.md" || first["title"] == "" || first["where"] != "p. 3" || first["reportedBy"] != "carol" ||
		first["status"] != "open" || first["reportedAt"] == nil || first["resolvedBy"] != nil || !strings.Contains(fmt.Sprint(first["text"]), "ZqxReportText") {
		t.Fatalf("the report object: %v", first)
	}
	for who, want := range map[string][]string{
		"carol": sorted(r1, rbig),     // the reporter sees their own; she is the owner of d2 but cannot read it
		"dan":   sorted(r1, rbig, r2), // the owner of d1, and the reporter of r2
		"mgr":   sorted(r1, rbig),     // the manager of the base, for the documents he can read
		"alice": sorted(r1, rbig, r2), // an administrator sees them all
		"eve":   nil,                  // a reader who owns nothing and reported nothing
		"bob":   nil,                  // a writer, not a manager
	} {
		if g := r.seen(who, ""); fmt.Sprint(g) != fmt.Sprint(want) && !(len(g) == 0 && len(want) == 0) {
			t.Errorf("%s sees %v, want %v", who, g, want)
		}
	}
	if g := r.seen("dan", "?assignedToMe=true"); fmt.Sprint(g) != fmt.Sprint(sorted(r1, rbig)) {
		t.Errorf("assigned to dan: %v", g)
	}
	if g := r.seen("carol", "?assignedToMe=true"); len(g) != 0 {
		t.Errorf("carol owns d2 but cannot read it: %v", g)
	}
	if g := r.seen("alice", "?knowledgeBase=ent"); len(g) != 3 {
		t.Errorf("by base: %v", g)
	}
	if g := r.seen("alice", "?knowledgeBase=elsewhere"); len(g) != 0 {
		t.Errorf("by another base: %v", g)
	}
	if g := r.seen("alice", "?status=resolved"); len(g) != 0 {
		t.Errorf("none resolved yet: %v", g)
	}
	if g := r.seen("erin", ""); len(g) != 0 {
		t.Errorf("another tenant: %v", g)
	}
	e.must(422, "GET", "/v1/knowledge/reports?status=bogus", "alice", nil)

	// a member's personal base: the member, and no administrator
	e.must(201, "POST", "/v1/knowledge/documents", "bob", func() map[string]any {
		d := kbDoc("member-notes", "kb://me/mine.md", "", "# Mine\nprivate notes\n")
		d["owner"] = "carol"
		return d
	}())
	mine := e.must(200, "GET", "/v1/knowledge/documents", "bob", nil)["documents"].([]any)[0].(map[string]any)["documentId"].(string)
	r.report("carol", mine, "", "I try", 404)
	pr := r.report("bob", mine, "", "my own note to self", 201)
	for who, want := range map[string][]string{"bob": {pr}, "alice": {}, "carol": {}} {
		if g := r.seen(who, "?knowledgeBase="+ownBase(e, "bob")); len(g) != len(want) {
			t.Errorf("personal base: %s sees %v", who, g)
		}
	}

	// the right to resolve: the owner, the manager of the base, an administrator
	body := map[string]any{"note": "checked and fixed"}
	e.must(403, "POST", "/v1/knowledge/reports/"+r1+"/resolve", "carol", body) // the reporter sees it, and may not resolve it
	e.must(404, "POST", "/v1/knowledge/reports/"+r1+"/resolve", "eve", body)   // a reader who cannot see it
	e.must(404, "POST", "/v1/knowledge/reports/"+r2+"/resolve", "mgr", body)   // the manager cannot read d2
	e.must(404, "POST", "/v1/knowledge/reports/"+r1+"/resolve", "erin", body)
	e.must(404, "POST", "/v1/knowledge/reports/00000000-0000-4000-8000-000000000000/resolve", "alice", body)
	res := e.must(200, "POST", "/v1/knowledge/reports/"+r1+"/resolve", "mgr", body)
	if res["status"] != "resolved" || res["resolvedBy"] != "mgr" || res["resolvedAt"] == nil || res["note"] != "checked and fixed" || res["reportId"] != r1 {
		t.Fatalf("resolved: %v", res)
	}
	e.must(409, "POST", "/v1/knowledge/reports/"+r1+"/resolve", "dan", body)
	e.must(200, "POST", "/v1/knowledge/reports/"+rbig+"/resolve", "dan", map[string]any{})
	e.must(200, "POST", "/v1/knowledge/reports/"+r2+"/resolve", "alice", body)
	e.must(422, "POST", "/v1/knowledge/reports/"+pr+"/resolve", "bob", map[string]any{"note": strings.Repeat("n", 2001)})
	if g := r.seen("alice", "?status=resolved"); len(g) != 3 {
		t.Errorf("resolved: %v", g)
	}
	if g := r.seen("alice", "?status=open"); len(g) != 0 {
		t.Errorf("open: %v", g)
	}
	if g := r.seen("carol", "?status=resolved"); len(g) != 2 {
		t.Errorf("the reporter sees the outcome: %v", g)
	}

	// the audit names ids, never what the reporter wrote
	for _, ev := range e.must(200, "GET", "/api/v1/audit?limit=1000", "alice", nil)["events"].([]any) {
		if s := fmt.Sprint(ev); strings.Contains(s, "ZqxReportText") || strings.Contains(s, "checked and fixed") {
			t.Fatalf("an audit event carries a report's text: %s", s)
		}
	}
	if auditCount(e, "knowledge.report.create", r1) != 1 || auditCount(e, "knowledge.report.resolve", r1) != 1 {
		t.Fatal("a report and its resolution are audited")
	}
	var forced bool
	if err := ownerScan(t, e.ownerURL, `SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE relname = 'knowledge_reports'`, []any{&forced}); err != nil || !forced {
		t.Fatalf("row security on the reports: %v %v", forced, err)
	}
}

func TestErasingTheReporterEmptiesTheirReports(t *testing.T) {
	r := newReportEnv(t)
	e := r.e
	personalDoc(e, "carol", "seed") // a subject erasure needs something of the subject's to match
	id := r.report("carol", r.d1, "page ZqxWhereSecret", "My name is Carol and ZqxReporterSecret", 201)
	r.report("eve", r.d1, "", "another reporter's text ZqxOtherReporter", 201)
	e.must(200, "POST", "/v1/knowledge/reports/"+id+"/resolve", "dan", map[string]any{"note": "thanks"})
	e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"subject": "carol", "reason": "leaving"})
	if _, err := e.store.Purge(t.Context(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var leaks int
	if err := ownerQuery(t, e.ownerURL, `SELECT count(*) FROM knowledge_reports WHERE reported_by = 'carol' OR text LIKE '%ZqxReporterSecret%' OR where_text LIKE '%ZqxWhereSecret%'`, &leaks); err != nil || leaks != 0 {
		t.Fatalf("the reporter's words and name are gone: %d %v", leaks, err)
	}
	var found map[string]any
	for _, x := range e.must(200, "GET", "/v1/knowledge/reports", "dan", nil)["reports"].([]any) {
		if m := x.(map[string]any); m["reportId"] == id {
			found = m
		}
	}
	if found == nil || found["text"] != "[erased]" || found["reportedBy"] != "[erased]" || found["status"] != "resolved" || found["documentId"] != r.d1 || found["where"] != "" && found["where"] != nil {
		t.Fatalf("a placeholder stays for the owner: %v", found)
	}
	if n := len(r.seen("dan", "")); n != 2 {
		t.Fatalf("the other reporter's report is untouched: %d", n)
	}
	for _, ev := range e.must(200, "GET", "/api/v1/audit?limit=1000", "alice", nil)["events"].([]any) {
		if strings.Contains(fmt.Sprint(ev), "ZqxReporterSecret") {
			t.Fatalf("audit: %v", ev)
		}
	}
}

func TestErasingTheResolverEmptiesWhatTheyWrote(t *testing.T) {
	r := newReportEnv(t)
	e := r.e
	if err := e.addUser("frank"); err != nil {
		t.Fatal(err)
	}
	e.must(201, "POST", "/v1/knowledge/documents", "dan", kbDoc("member-notes", "kb://me/x.md", "", "# X\nnotes\n"))
	id := r.report("carol", r.d1, "", "wrong", 201)
	e.must(200, "POST", "/v1/knowledge/reports/"+id+"/resolve", "dan", map[string]any{"note": "ZqxResolverNote by dan"})
	e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"subject": "dan", "reason": "leaving"})
	if _, err := e.store.Purge(t.Context(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var leaks int
	if err := ownerQuery(t, e.ownerURL, `SELECT count(*) FROM knowledge_reports WHERE resolved_by = 'dan' OR note LIKE '%ZqxResolverNote%'`, &leaks); err != nil || leaks != 0 {
		t.Fatalf("the resolver's name and note are gone: %d %v", leaks, err)
	}
}

func TestErasingADocumentDeletesTheReportsAgainstIt(t *testing.T) {
	r := newReportEnv(t)
	e := r.e
	r.report("carol", r.d1, "", "wrong ZqxDocReport", 201)
	keep := r.report("dan", r.d2, "", "this one stays", 201)
	e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"documentIds": []string{r.d1}, "reason": "mistake"})
	if _, err := e.store.Purge(t.Context(), e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var gone, kept int
	if err := ownerScan(t, e.ownerURL, `SELECT (SELECT count(*) FROM knowledge_reports WHERE document_id = $1 OR text LIKE '%ZqxDocReport%'), (SELECT count(*) FROM knowledge_reports WHERE id = $2)`, []any{&gone, &kept}, r.d1, keep); err != nil {
		t.Fatal(err)
	}
	if gone != 0 || kept != 1 {
		t.Fatalf("reports of the erased document: %d, others: %d", gone, kept)
	}
	if g := r.seen("alice", ""); len(g) != 1 {
		t.Fatalf("%v", g)
	}
	// reporting on an erased document is a 404, like reading it
	r.report("carol", r.d1, "", "late", 404)
}
