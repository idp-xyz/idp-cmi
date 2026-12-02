package integration

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"idp-cmi/internal/kbzip"
)

func md(text string) []byte { return []byte(text) }

func TestImportExpandsAnArchiveThroughTheNormalUploadPath(t *testing.T) {
	c := newConv(t)
	c.tag("IMPPDF")
	notes := "# Notes\nThe ZqxImpMd text is here.\n"
	archive := zipOf(t,
		zmember{name: "a.pdf", data: md("%PDF-1.4 IMPPDF")},
		zmember{name: "docs/notes.md", data: md(notes)},
		zmember{name: "docs/more/", data: nil},
		zmember{name: "docs/more/guide.txt", data: md("plain ZqxImpTxt text")},
		zmember{name: "docs/copy-of-notes.md", data: md(notes), deflate: true},
		zmember{name: "docs/文档 1.md", data: md("# 文档\nZqxImpCjk 内容\n")},
	)
	st, id, out := startImport(c.e, "bob", "knowledgeBase=me&pathPrefix=import/q1", archive)
	if st != 202 || id == "" {
		t.Fatalf("start %d %v", st, out)
	}
	if st, imp := getImport(c.e, "bob", id); st != 200 || imp["status"] != "running" || len(importEntries(imp)) != 0 {
		t.Fatalf("queued: %d %v", st, imp)
	}
	runImports(t, c.e)
	c.drain()
	st, imp := getImport(c.e, "bob", id)
	if st != 200 || imp["status"] != "done" || importCount(imp, "total") != 5 || importCount(imp, "imported") != 4 || importCount(imp, "duplicates") != 1 || importCount(imp, "errors") != 0 {
		t.Fatalf("done: %d %v", st, imp)
	}
	es := importEntries(imp)
	base := ownBase(c.e, "bob")
	for path, want := range map[string]string{
		"a.pdf":                 "kb://" + base + "/import/q1/a.pdf",
		"docs/notes.md":         "kb://" + base + "/import/q1/docs/notes.md",
		"docs/more/guide.txt":   "kb://" + base + "/import/q1/docs/more/guide.txt",
		"docs/文档 1.md":          "kb://" + base + "/import/q1/docs/%E6%96%87%E6%A1%A3%201.md",
		"docs/copy-of-notes.md": "kb://" + base + "/import/q1/docs/copy-of-notes.md",
	} {
		if es[path] == nil || es[path]["uri"] != want || es[path]["error"] != nil {
			t.Fatalf("%s: %v (want uri %s)", path, es[path], want)
		}
	}
	dup := es["docs/copy-of-notes.md"]
	d, _ := dup["duplicateOf"].(map[string]any)
	if d == nil || d["documentId"] != es["docs/notes.md"]["documentId"] || dup["documentId"] == nil {
		t.Fatalf("an identical file is stored once and is an alias: %v", dup)
	}
	// every entry went through the upload path: text searchable, originals downloadable, the PDF converted, the alias listed
	for _, w := range []string{"ZqxImpMd", "ZqxImpTxt", "ZqxImpCjk", "ZqxDIMPPDF"} {
		if len(c.hits("bob", w)) != 1 {
			t.Fatalf("%s is searchable once: %v", w, c.hits("bob", w))
		}
	}
	pdf := es["a.pdf"]["documentId"].(string)
	if doc := c.doc("bob", pdf); doc["status"] != "active" || ingestOf(doc)["state"] != "succeeded" {
		t.Fatalf("the PDF is converted as an upload's is: %v", doc)
	}
	if st, _, body := c.e.callBytes(http.MethodGet, "/v1/knowledge/documents/"+es["docs/notes.md"]["documentId"].(string)+"/original", "bob", "", nil); st != 200 || string(body) != notes {
		t.Fatalf("original of a text entry: %d %q", st, body)
	}
	if got := aliasesOf(c.doc("bob", es["docs/notes.md"]["documentId"].(string))); len(got) != 1 {
		t.Fatalf("aliases %v", got)
	}
	// who may look at the job: the importer and an administrator
	if st, _ := getImport(c.e, "carol", id); st != 404 {
		t.Fatalf("carol %d", st)
	}
	if st, _ := getImport(c.e, "alice", id); st != 404 {
		t.Fatalf("an administrator reads another member's import only by naming the member (D53): %d", st)
	}
	if st, _ := c.e.call("GET", "/v1/knowledge/imports/"+id+"?subject=bob", "alice", nil); st != 200 {
		t.Fatalf("naming the member: %d", st)
	}
	if st, _ := getImport(c.e, "bob", "00000000-0000-4000-8000-000000000000"); st != 404 {
		t.Fatalf("unknown %d", st)
	}
	if auditCount(c.e, "knowledge.import.create", id) != 1 || auditCount(c.e, "knowledge.import.done", id) != 1 {
		t.Fatal("the import is audited")
	}
	var forced bool
	if err := ownerScan(t, c.e.ownerURL, `SELECT bool_and(relrowsecurity AND relforcerowsecurity) FROM pg_class WHERE relname IN ('knowledge_imports', 'knowledge_import_entries')`, []any{&forced}); err != nil || !forced {
		t.Fatalf("row security on the import tables: %v %v", forced, err)
	}
}

func TestImportAppliesTheDefaultMetadata(t *testing.T) {
	c := newConv(t)
	q := url.Values{"knowledgeBase": {"me"}, "docType": {"policy"}, "owner": {"carol"}, "sensitivity": {"confidential"}, "reviewDue": {"2031-01-01T00:00:00Z"}, "validFrom": {"2026-01-01T00:00:00Z"},
		"entities": {`[{"type":"customer","id":"acme"}]`}}
	st, id, out := startImport(c.e, "bob", q.Encode(), zipOf(t, zmember{name: "p.md", data: md("# P\nZqxMeta text\n")}))
	if st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", id)
	doc := c.doc("bob", importEntries(imp)["p.md"]["documentId"].(string))
	if doc["docType"] != "policy" || doc["owner"] != "carol" || doc["sensitivity"] != "confidential" || doc["reviewDue"] == nil || doc["validFrom"] == nil || fmt.Sprint(doc["entities"]) != "[map[id:acme type:customer]]" {
		t.Fatalf("defaults: %v", doc)
	}
	// the same fields as request headers
	st, id, out = startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "q.md", data: md("# Q\nZqxMeta2 text\n")}))
	_ = out
	req, _ := http.NewRequest(http.MethodPost, c.e.api.URL+"/v1/knowledge/imports?knowledgeBase=me", bytes.NewReader(zipOf(t, zmember{name: "r.md", data: md("# R\nZqxMeta3 text\n")})))
	req.Header.Set("Authorization", "Bearer "+c.e.tokens["bob"])
	req.Header.Set("Content-Type", "application/zip")
	req.Header.Set("Idp-Doc-Type", "sop")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 202 {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	runImports(t, c.e)
	_ = st
	_ = id
	var n int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_documents WHERE doc_type = 'sop'`, &n); err != nil || n != 1 {
		t.Fatalf("header default: %d %v", n, err)
	}
}

func TestImportRefusesWhatTheLimitsRefuse(t *testing.T) {
	c := newConv(t)
	zeros := make([]byte, 20<<20)
	oversize := make([]byte, 25<<20+1)
	badUTF8 := []byte("# bad\n\xff\xfe not text\n")
	type tc struct {
		name   string
		member zmember
		extra  []zmember
		want   string // in the error of the entry named by path
		path   string
	}
	cases := []tc{
		{name: "a high-ratio entry", member: zmember{name: "bomb.txt", data: zeros, deflate: true}, want: "ratio", path: "bomb.txt"},
		{name: "path traversal", member: zmember{name: "../x.md", data: md("# x")}, want: "..", path: "../x.md"},
		{name: "path traversal inside", member: zmember{name: "a/../../x.md", data: md("# x")}, want: "..", path: "a/../../x.md"},
		{name: "absolute path", member: zmember{name: "/etc/x.md", data: md("# x")}, want: "absolute", path: "/etc/x.md"},
		{name: "backslash", member: zmember{name: `win\x.md`, data: md("# x")}, want: "backslash", path: `win\x.md`},
		{name: "a nested archive", member: zmember{name: "inner.zip", data: []byte("PK\x03\x04 nested")}, want: "archive", path: "inner.zip"},
		{name: "a symlink", member: zmember{name: "link.md", data: md("target.md"), mode: os.ModeSymlink | 0o777}, want: "link", path: "link.md"},
		{name: "a device file", member: zmember{name: "dev.md", data: nil, mode: os.ModeDevice | 0o666}, want: "link", path: "dev.md"},
		{name: "a name that is not UTF-8", member: zmember{name: "\xff\xfe.md", data: md("# x")}, want: "UTF-8", path: "\uFFFD.md"},
		{name: "duplicate normalized paths", member: zmember{name: "d/\u00e9.md", data: md("# one")}, extra: []zmember{{name: "d/e\u0301.md", data: md("# two")}}, want: "duplicate", path: "d/e\u0301.md"},
		{name: "a type outside the list", member: zmember{name: "run.exe", data: []byte("MZ")}, want: "not accepted", path: "run.exe"},
		{name: "html is not on the import list", member: zmember{name: "page.html", data: []byte("<b>x</b>")}, want: "not accepted", path: "page.html"},
		{name: "a file above the limit of its type", member: zmember{name: "huge.txt", data: oversize}, want: "larger", path: "huge.txt"},
		{name: "text that is not UTF-8", member: zmember{name: "bad.md", data: badUTF8}, want: "UTF-8", path: "bad.md"},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			ms := append([]zmember{{name: "good.md", data: md("# Good\nZqxGood text\n")}, k.member}, k.extra...)
			st, id, out := startImport(c.e, "bob", "knowledgeBase=me&pathPrefix=lim", zipOf(t, ms...))
			if st != 202 {
				t.Fatalf("start %d %v", st, out)
			}
			runImports(t, c.e)
			_, imp := getImport(c.e, "bob", id)
			es := importEntries(imp)
			e := es[k.path]
			if imp["status"] != "done" || e == nil || e["documentId"] != nil || !strings.Contains(fmt.Sprint(e["error"]), k.want) {
				t.Fatalf("%s: want an error with %q on %q, got %v", k.name, k.want, k.path, imp)
			}
			if g := es["good.md"]; g == nil || g["documentId"] == nil && g["duplicateOf"] == nil {
				t.Fatalf("a refused entry does not stop the others: %v", imp)
			}
			if importCount(imp, "errors") < 1 {
				t.Fatalf("counts %v", imp["counts"])
			}
		})
	}
	var n int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_documents WHERE title !~ '^good$' AND title !~ '^(x|one|é)$'`, &n); err != nil || n != 0 {
		t.Fatalf("a refused entry leaves no document: %d %v", n, err)
	}
}

func TestImportRefusesAWholePackage(t *testing.T) {
	c := newConv(t)
	var many []zmember
	for i := 0; i < 1001; i++ {
		many = append(many, zmember{name: fmt.Sprintf("f%d.md", i), data: md("# x")})
	}
	for name, tc := range map[string]struct {
		body    []byte
		limits  kbzip.Limits
		want    string
		entries int
	}{
		"too many entries": {body: zipOf(t, many...), want: "1000"},
		"not a zip":        {body: []byte("this is not an archive"), want: "zip"},
		"too much data":    {body: zipOf(t, zmember{name: "a.txt", data: bytes.Repeat([]byte("a"), 3<<20)}, zmember{name: "b.txt", data: bytes.Repeat([]byte("b"), 3<<20)}), limits: kbzip.Limits{MaxTotal: 5 << 20}, want: "total"},
	} {
		st, id, out := startImport(c.e, "bob", "knowledgeBase=me", tc.body)
		if st != 202 {
			t.Fatalf("%s: %d %v", name, st, out)
		}
		im := newImporter(c.e, tc.limits, nil)
		for im.tick(t) > 0 {
		}
		_, imp := getImport(c.e, "bob", id)
		if imp["status"] != "failed" || !strings.Contains(strings.ToLower(fmt.Sprint(imp["error"])), tc.want) || len(importEntries(imp)) != 0 {
			t.Fatalf("%s: %v", name, imp)
		}
		if auditCount(c.e, "knowledge.import.failed", id) != 1 {
			t.Fatalf("%s: the failure is audited", name)
		}
	}
	var n int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_documents`, &n); err != nil || n != 0 {
		t.Fatalf("no document came of a refused package: %d %v", n, err)
	}
	if left := c.mem.Keys(); len(left) != 0 {
		t.Fatalf("a finished job keeps no archive in the store: %v", left)
	}
}

func TestImportQuotaIsTheUploadQuota(t *testing.T) {
	c := newConv(t)
	c.e.store.Knowledge.PersonalQuotaDocuments = 2
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "1.md", data: md("# 1\nONE\n")}, zmember{name: "2.md", data: md("# 2\nTWO\n")}, zmember{name: "3.md", data: md("# 3\nTHREE\n")}))
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", id)
	es := importEntries(imp)
	if es["1.md"]["documentId"] == nil || es["2.md"]["documentId"] == nil || es["3.md"]["documentId"] != nil || !strings.Contains(strings.ToLower(fmt.Sprint(es["3.md"]["error"])), "quota") {
		t.Fatalf("%v", imp)
	}
}

func TestImportPermissionsFollowTheKindOfBase(t *testing.T) {
	c := newConv(t)
	e := c.e
	one := zipOf(t, zmember{name: "x.md", data: md("# X\nZqxPerm text\n")})
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", map[string]any{"subjects": []string{"bob"}}, 0, 0))
	e.must(200, "PUT", "/api/v1/units", "alice", map[string]any{"kind": "team", "id": "lane", "displayName": "Lane", "members": []string{"bob"}, "roles": []string{}})
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("lane-docs", "team", "lane", "handbook", map[string]any{"subjects": []string{"bob"}}, 0, 0))
	personalDoc(e, "carol", "seed")
	carolBase := ownBase(e, "carol")

	// a member writes only their own personal base
	for _, who := range []string{"carol", "bob", "dan"} {
		if st, _, out := startImport(e, who, "knowledgeBase=me", one); st != 202 {
			t.Fatalf("%s into me: %d %v", who, st, out)
		}
	}
	// another member's personal base is not found, for a member and for an administrator
	for _, who := range []string{"bob", "alice"} {
		if st, _, _ := startImport(e, who, "knowledgeBase="+carolBase, one); st != 404 {
			t.Fatalf("%s into carol's base: %d", who, st)
		}
	}
	// an enterprise base: the administrators only
	if st, _, _ := startImport(e, "bob", "knowledgeBase=ent", one); st != 403 {
		t.Fatalf("bob, manager of a team base but not an administrator, into the enterprise base: %d", st)
	}
	if st, _, _ := startImport(e, "carol", "knowledgeBase=ent", one); st != 403 {
		t.Fatalf("carol into the enterprise base: %d", st)
	}
	if st, _, out := startImport(e, "alice", "knowledgeBase=ent&pathPrefix=eu/2026", one); st != 202 {
		t.Fatalf("alice into the enterprise base: %d %v", st, out)
	}
	// a unit base: its managers
	if st, _, out := startImport(e, "bob", "knowledgeBase=lane-docs", one); st != 202 {
		t.Fatalf("bob, a manager, into the team base: %d %v", st, out)
	}
	if st, _, _ := startImport(e, "carol", "knowledgeBase=lane-docs", one); st != 404 {
		t.Fatalf("carol, who cannot see the team base: %d", st)
	}
	// everything else
	if st, _, _ := startImport(e, "bob", "knowledgeBase=nowhere", one); st != 404 {
		t.Fatalf("no such base: %d", st)
	}
	if st, _, _ := startImport(e, "bob", "", one); st != 422 {
		t.Fatalf("no base named: %d", st)
	}
	for _, p := range []string{"../up", "/abs", `a\b`} {
		if st, _, _ := startImport(e, "bob", "knowledgeBase=me&pathPrefix="+url.QueryEscape(p), one); st != 422 {
			t.Fatalf("prefix %q: %d", p, st)
		}
	}
	if st, _, _ := e.callBytes(http.MethodPost, "/v1/knowledge/imports?knowledgeBase=me", "erin", "application/zip", one); st != 404 && st != 403 && st != 422 {
		t.Fatalf("another tenant's administrator: %d", st)
	}
	e.must(200, "POST", "/api/v1/knowledge/bases/lane-docs/archive", "alice", nil)
	if st, _, _ := startImport(e, "bob", "knowledgeBase=lane-docs", one); st != 409 {
		t.Fatalf("an archived base: %d", st)
	}
	// the jobs that were accepted run with the rights of the person who started them, as a normal upload would
	runImports(t, e)
	var n int
	if err := ownerQuery(t, e.ownerURL, `SELECT count(*) FROM knowledge_documents d JOIN knowledge_bases kb ON kb.id = d.knowledge_base_id WHERE kb.name = 'ent' AND d.created_by = 'alice' AND d.uri = 'kb://ent/eu/2026/x.md'`, &n); err != nil || n != 1 {
		t.Fatalf("the administrator's entry is in the enterprise base: %d %v", n, err)
	}
}

func TestAnImportEntryIsVisibleAsItFinishesAndSurvivesARestart(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 1; i <= 5; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("n%d.md", i), data: md(fmt.Sprintf("# N%d\nZqxRestart%d text\n", i, i))})
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, ms...))
	// the worker dies after two entries: its lease is still held
	first := newImporter(c.e, kbzip.Limits{}, func(importID string, done int) bool { return done < 2 })
	if first.tick(t) != 1 {
		t.Fatal("the worker took the job")
	}
	st, imp := getImport(c.e, "bob", id)
	if st != 200 || imp["status"] != "running" || len(importEntries(imp)) != 2 || importCount(imp, "imported") != 2 {
		t.Fatalf("two entries are visible while the job runs: %v", imp)
	}
	// nobody else takes the job while the lease is live
	if newImporter(c.e, kbzip.Limits{}, nil).tick(t) != 0 {
		t.Fatal("a job under a live lease is taken")
	}
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET lease_until = now() - interval '1 second'`)
	second := newImporter(c.e, kbzip.Limits{}, nil)
	if second.tick(t) != 1 {
		t.Fatal("the lapsed job is taken again")
	}
	_, imp = getImport(c.e, "bob", id)
	if imp["status"] != "done" || len(importEntries(imp)) != 5 || importCount(imp, "imported") != 5 || importCount(imp, "errors") != 0 {
		t.Fatalf("resumed: %v", imp)
	}
	var docs int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_documents`, &docs); err != nil || docs != 5 {
		t.Fatalf("each file is one document, none twice: %d %v", docs, err)
	}
	for i := 1; i <= 5; i++ {
		if len(c.hits("bob", fmt.Sprintf("ZqxRestart%d", i))) != 1 {
			t.Fatalf("file %d is searchable once", i)
		}
	}
	if len(c.mem.Keys()) != 5 {
		t.Fatalf("five originals and no archive: %v", c.mem.Keys())
	}
}

func TestAnImportWhoseArchiveIsGoneFailsCleanly(t *testing.T) {
	c := newConv(t)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "a.md", data: md("# A\ntext\n")}))
	for _, k := range c.mem.Keys() {
		if err := c.mem.Delete(t.Context(), k); err != nil {
			t.Fatal(err)
		}
	}
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "failed" || imp["error"] == nil || imp["error"] == "" {
		t.Fatalf("%v", imp)
	}
}

func TestAJobThatKeepsFailingToRunEndsFailed(t *testing.T) {
	c := newConv(t)
	var ms []zmember
	for i := 0; i < 10; i++ {
		ms = append(ms, zmember{name: fmt.Sprintf("f%d.md", i), data: md(fmt.Sprintf("# F%d\ntext\n", i))})
	}
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, ms...))
	im := newImporter(c.e, kbzip.Limits{}, func(string, int) bool { return false })
	for i := 0; i < 6; i++ { // each attempt dies at once, leaving the lease behind
		ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET lease_until = now() - interval '1 second' WHERE lease_until IS NOT NULL`)
		im.tick(t)
	}
	_, imp := getImport(c.e, "bob", id)
	if imp["status"] != "failed" || !strings.Contains(fmt.Sprint(imp["error"]), "attempts") {
		t.Fatalf("a job that was tried to the limit fails and says so: %v", imp)
	}
}

func TestErasingTheImporterErasesTheJobRecord(t *testing.T) {
	c := newConv(t)
	_, id, _ := startImport(c.e, "bob", "knowledgeBase=me&pathPrefix=secret-project", zipOf(t, zmember{name: "plan/launch-date.md", data: md("# Plan\nZqxLaunch text\n")}))
	runImports(t, c.e)
	// a second job is still waiting for its turn when the erasure comes
	_, waiting, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "w.md", data: md("# W\ntext\n")}))
	c.e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"subject": "bob", "reason": "leaving"})
	if _, err := c.e.store.Purge(t.Context(), c.e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var jobs, entries, leaks int
	if err := ownerScan(t, c.e.ownerURL, `SELECT (SELECT count(*) FROM knowledge_imports), (SELECT count(*) FROM knowledge_import_entries),
		(SELECT count(*) FROM knowledge_imports WHERE requested_by = 'bob') + (SELECT count(*) FROM knowledge_import_entries WHERE path LIKE '%launch%' OR uri LIKE '%launch%')`, []any{&jobs, &entries, &leaks}); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 || entries != 0 || leaks != 0 {
		t.Fatalf("the job record is gone: %d jobs, %d entries, %d naming the importer or the path", jobs, entries, leaks)
	}
	if st, _ := getImport(c.e, "bob", id); st != 404 {
		t.Fatalf("%d", st)
	}
	if st, _ := getImport(c.e, "alice", waiting); st != 404 {
		t.Fatalf("%d", st)
	}
	if left := c.mem.Keys(); len(left) != 0 {
		t.Fatalf("the waiting archive and the originals are gone from the store: %v", left)
	}
}

func TestErasingADocumentClearsItsEntry(t *testing.T) {
	c := newConv(t)
	c.e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", nil, 0, 0))
	_, id, _ := startImport(c.e, "alice", "knowledgeBase=ent&pathPrefix=hr", zipOf(t, zmember{name: "dismissals-2026.md", data: md("# D\nZqxSecretList text\n")}, zmember{name: "ok.md", data: md("# OK\nZqxOkText text\n")}))
	runImports(t, c.e)
	_, imp := getImport(c.e, "alice", id)
	doc := importEntries(imp)["dismissals-2026.md"]["documentId"].(string)
	c.e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"documentIds": []string{doc}, "reason": "mistake"})
	if _, err := c.e.store.Purge(t.Context(), c.e.tenantA, 5); err != nil {
		t.Fatal(err)
	}
	var leaks int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_import_entries WHERE path LIKE '%dismissals%' OR uri LIKE '%dismissals%'`, &leaks); err != nil || leaks != 0 {
		t.Fatalf("the entry of an erased document names no file: %d %v", leaks, err)
	}
	_, imp = getImport(c.e, "alice", id)
	if len(importEntries(imp)) != 2 || importEntries(imp)["ok.md"]["documentId"] == nil {
		t.Fatalf("the other entry stays: %v", imp)
	}
}
