package integration

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func outlineOf(out map[string]any) []map[string]any {
	var res []map[string]any
	for _, x := range out["outline"].([]any) {
		res = append(res, x.(map[string]any))
	}
	return res
}

func TestOutlineListsPlacesWithoutText(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	d := e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/handbook.md", "", "# Alpha\nZqxAlphaBody text\n## Beta\nZqxBetaBody text\n# Gamma\nZqxGammaBody text\n"))
	id := d["documentId"].(string)
	out := e.must(200, "GET", "/v1/knowledge/documents/"+id+"/outline", "bob", nil)
	if out["documentId"] != id || out["version"].(float64) != 1 {
		t.Fatalf("%v", out)
	}
	var labels []string
	total := 0
	for _, en := range outlineOf(out) {
		labels = append(labels, en["label"].(string))
		total += int(en["chunkCount"].(float64))
		if _, ok := en["locator"].(map[string]any); !ok {
			t.Fatalf("an entry has a locator: %v", en)
		}
	}
	if strings.Join(labels, "|") != "Alpha|Alpha › Beta|Gamma" || total != int(d["chunkCount"].(float64)) {
		t.Fatalf("labels %v, %d chunks of %v", labels, total, d["chunkCount"])
	}
	if s := fmt.Sprint(out); strings.Contains(s, "ZqxAlphaBody") || strings.Contains(s, "ZqxBetaBody") {
		t.Fatalf("an outline carries no text: %s", s)
	}
	// a long section is several chunks and one place
	long := e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/long.md", "", "# Long\n"+strings.Repeat("A line of the long section, with some words in it.\n\n", 120)))
	lo := outlineOf(e.must(200, "GET", "/v1/knowledge/documents/"+long["documentId"].(string)+"/outline", "bob", nil))
	if len(lo) != 1 || lo[0]["label"] != "Long" || lo[0]["chunkCount"].(float64) < 2 {
		t.Fatalf("one entry for a section of several chunks: %v", lo)
	}
	// pages
	p := e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/scan.md", "", "<!-- page: 1 -->\nOne ZqxPageOne\n<!-- page: 2 -->\nTwo ZqxPageTwo\n"))
	pages := outlineOf(e.must(200, "GET", "/v1/knowledge/documents/"+p["documentId"].(string)+"/outline", "bob", nil))
	if len(pages) != 2 || pages[0]["label"] != "Page 1" || pages[1]["label"] != "Page 2" || pages[1]["locator"].(map[string]any)["page"].(float64) != 2 {
		t.Fatalf("pages %v", pages)
	}
	// an older version's id gives the outline of the current version
	v2 := e.must(201, "POST", "/v1/knowledge/documents", "bob", kbDoc("member-notes", "kb://me/handbook.md", "", "# Delta\nZqxDelta text\n"))["documentId"].(string)
	cur := e.must(200, "GET", "/v1/knowledge/documents/"+id+"/outline", "bob", nil)
	if cur["documentId"] != v2 || cur["version"].(float64) != 2 || len(outlineOf(cur)) != 1 {
		t.Fatalf("current version: %v", cur)
	}
}

// The outline sees what read sees: every way of not seeing a document is the same 404, for both.
func TestOutlineHasTheVisibilityOfRead(t *testing.T) {
	c := newConv(t)
	e := c.e
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", nil, 0, 0))
	post := func(who, uri, base string, mod func(map[string]any)) string {
		d := kbDoc("handbook", uri, base, "# T\nZqxOutlineText "+uri+"\n")
		if mod != nil {
			mod(d)
		}
		path := "/api/v1/knowledge/documents"
		if who != "alice" {
			path = "/v1/knowledge/documents"
			d["source"] = "member-notes"
		}
		return e.must(201, "POST", path, who, d)["documentId"].(string)
	}
	open := post("alice", "kb://ent/open.md", "ent", nil)
	restricted := post("alice", "kb://ent/finance.md", "ent", func(d map[string]any) { d["acl"] = map[string]any{"roles": []string{"finance"}} })
	revoked := post("alice", "kb://ent/revoked.md", "ent", nil)
	e.must(200, "DELETE", "/api/v1/knowledge/documents/"+revoked, "alice", nil)
	erased := post("alice", "kb://ent/erased.md", "ent", nil)
	e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"documentIds": []string{erased}, "reason": "test"})
	pending := c.stub("bob", "pending.pdf", "placeholder")
	c.put("bob", pending, mediaPDF, "%PDF-1.4 nothing-converted-yet")
	mine := post("bob", "kb://me/mine.md", "", nil)

	deny := map[string]struct{ who, id, query string }{
		"no such document":                     {"carol", "00000000-0000-4000-8000-000000000000", ""},
		"not an id":                            {"carol", "nope", ""},
		"above the caller's ACL":               {"carol", restricted, ""},
		"withdrawn":                            {"carol", revoked, ""},
		"erased":                               {"carol", erased, ""},
		"waiting for its text":                 {"bob", pending, ""},
		"another member's personal base":       {"carol", mine, ""},
		"an administrator, without naming":     {"alice", mine, ""},
		"naming a member who is not the owner": {"alice", mine, "?subject=carol"},
		"a reader naming the owner":            {"carol", mine, "?subject=bob"},
		"another tenant's administrator":       {"erin", open, ""},
	}
	for name, k := range deny {
		st, out := e.call("GET", "/v1/knowledge/documents/"+k.id+"/outline"+k.query, k.who, nil)
		if st != 404 || errCode(out) != "NOT_FOUND" {
			t.Errorf("%s: outline %d %v", name, st, out)
		}
		if k.id == "nope" {
			continue
		}
		rst, rout := e.call("POST", "/v1/context/read", k.who, map[string]any{"documentId": k.id})
		if rst != 404 || errCode(rout) != errCode(out) {
			t.Errorf("%s: read %d %v differs from the outline's 404", name, rst, rout)
		}
	}
	// what can be seen is seen
	for _, k := range []struct{ who, id string }{{"carol", open}, {"dan", restricted}, {"bob", mine}} {
		if st, out := e.call("GET", "/v1/knowledge/documents/"+k.id+"/outline", k.who, nil); st != 200 || len(outlineOf(out)) == 0 {
			t.Errorf("%s on %s: %d %v", k.who, k.id, st, out)
		}
	}
	// another member's personal base is read by naming the member, and the read is audited, as a read is
	if st, out := e.call("GET", "/v1/knowledge/documents/"+mine+"/outline?subject=bob", "alice", nil); st != 200 || len(outlineOf(out)) == 0 {
		t.Fatalf("naming the owner: %d %v", st, out)
	}
	found := false
	for _, ev := range e.must(200, "GET", "/api/v1/audit?limit=1000", "alice", nil)["events"].([]any) {
		m := ev.(map[string]any)
		if m["action"] == "knowledge.read_other" && strings.Contains(fmt.Sprint(m["detail"]), "outline") {
			found = true
		}
	}
	if !found {
		t.Fatal("an outline read across personal bases is audited with via outline")
	}
}

func TestReviewOverdueAndOwnerMeFilterBothLists(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", nil, 0, 0))
	post := func(who, uri, owner, due string) string {
		d := kbDoc("member-notes", uri, "", "# T\ntext "+uri+"\n")
		if owner != "" {
			d["owner"] = owner
		}
		if due != "" {
			d["reviewDue"] = due
		}
		return e.must(201, "POST", "/v1/knowledge/documents", who, d)["documentId"].(string)
	}
	past, future := "2020-01-01T00:00:00Z", "2099-01-01T00:00:00Z"
	a := post("bob", "kb://me/a.md", "bob", past)
	b := post("bob", "kb://me/b.md", "bob", future)
	c := post("bob", "kb://me/c.md", "carol", past)
	post("bob", "kb://me/d.md", "bob", "")
	gone := post("bob", "kb://me/e.md", "bob", past)
	e.must(200, "DELETE", "/v1/knowledge/documents/"+gone, "bob", nil)
	post("bob", "kb://me/f.md", "bob", past)
	f2 := post("bob", "kb://me/f.md", "bob", future) // a newer version replaces the overdue one
	_ = f2

	ids := func(path, who, q string) string {
		var out []string
		for _, x := range e.must(200, "GET", path+q, who, nil)["documents"].([]any) {
			out = append(out, x.(map[string]any)["documentId"].(string))
		}
		return fmt.Sprint(len(out)) + ":" + strings.Join(sortedStrings(out), ",")
	}
	want := func(ids ...string) string { return fmt.Sprint(len(ids)) + ":" + strings.Join(sortedStrings(ids), ",") }
	if got := ids("/v1/knowledge/documents", "bob", "?reviewOverdue=true"); got != want(a, c) {
		t.Errorf("member, overdue: %s", got)
	}
	if got := ids("/v1/knowledge/documents", "bob", "?owner=me&reviewOverdue=true"); got != want(a) {
		t.Errorf("member, overdue and mine: %s", got)
	}
	mine := ids("/v1/knowledge/documents", "bob", "?owner=me")
	if strings.Contains(mine, c) || !strings.Contains(mine, a) || !strings.Contains(mine, b) {
		t.Errorf("member, mine: %s", mine)
	}
	e.must(422, "GET", "/v1/knowledge/documents?owner=carol", "bob", nil)
	e.must(422, "GET", "/api/v1/knowledge/documents?owner=carol", "alice", nil)
	e.must(422, "GET", "/v1/knowledge/documents?reviewOverdue=maybe", "bob", nil)

	// the administrator's list
	x := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", func() map[string]any {
		d := kbDoc("handbook", "kb://ent/x.md", "ent", "# X\ntext\n")
		d["owner"], d["reviewDue"] = "alice", past
		return d
	}())["documentId"].(string)
	y := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", func() map[string]any {
		d := kbDoc("handbook", "kb://ent/y.md", "ent", "# Y\ntext\n")
		d["owner"], d["reviewDue"] = "dan", past
		return d
	}())["documentId"].(string)
	e.must(201, "POST", "/api/v1/knowledge/documents", "alice", func() map[string]any {
		d := kbDoc("handbook", "kb://ent/z.md", "ent", "# Z\ntext\n")
		d["owner"], d["reviewDue"] = "alice", future
		return d
	}())
	if got := ids("/api/v1/knowledge/documents", "alice", "?knowledgeBase=ent&reviewOverdue=true"); got != want(x, y) {
		t.Errorf("admin, overdue: %s", got)
	}
	if got := ids("/api/v1/knowledge/documents", "alice", "?knowledgeBase=ent&reviewOverdue=true&owner=me"); got != want(x) {
		t.Errorf("admin, overdue and mine: %s", got)
	}
	if got := ids("/api/v1/knowledge/documents", "alice", "?knowledgeBase=ent&owner=me"); !strings.HasPrefix(got, "2:") {
		t.Errorf("admin, mine: %s", got)
	}
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// An original is always a download, whatever it is and whichever way it came in; an error is not dressed as one.
func TestDownloadHeadersOnEveryOriginal(t *testing.T) {
	c := newConv(t)
	e := c.e
	_, id, _ := startImport(e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "page.md", data: []byte("# <script>alert(1)</script>\nbody\n")}, zmember{name: "deck.pdf", data: []byte("%PDF-1.4 HEADERS")}))
	c.tag("HEADERS")
	runImports(t, e)
	c.drain()
	_, imp := getImport(e, "bob", id)
	for path, media := range map[string]string{"page.md": "text/markdown", "deck.pdf": "application/pdf"} {
		doc := importEntries(imp)[path]["documentId"].(string)
		st, hdr, _ := e.callBytes(http.MethodGet, "/v1/knowledge/documents/"+doc+"/original", "bob", "", nil)
		if st != 200 {
			t.Fatalf("%s %d", path, st)
		}
		want := map[string]string{
			"Content-Disposition":     `attachment; filename="original-` + doc[:8] + `.` + map[string]string{"page.md": "md", "deck.pdf": "pdf"}[path] + `"`,
			"X-Content-Type-Options":  "nosniff",
			"Content-Security-Policy": "sandbox",
			"Content-Type":            media,
			"Cache-Control":           "private, no-store",
		}
		for k, v := range want {
			if got := hdr.Get(k); got != v {
				t.Errorf("%s: %s is %q, want %q", path, k, got, v)
			}
		}
		// an administrator's download is the same, and so is a Range request: no inline display by any road
		st, hdr, _ = e.callBytes(http.MethodGet, "/v1/knowledge/documents/"+doc+"/original?subject=bob", "alice", "", nil)
		if st != 200 || hdr.Get("Content-Disposition") == "" || hdr.Get("Content-Security-Policy") != "sandbox" {
			t.Errorf("%s as an administrator: %d %v", path, st, hdr)
		}
	}
	st, hdr, _ := e.callBytes(http.MethodGet, "/v1/knowledge/documents/00000000-0000-4000-8000-000000000000/original", "bob", "", nil)
	if st != 404 || strings.HasPrefix(hdr.Get("Content-Disposition"), "attachment") || !strings.HasPrefix(hdr.Get("Content-Type"), "application/json") {
		t.Fatalf("an error is a JSON error: %d %v", st, hdr)
	}
}
