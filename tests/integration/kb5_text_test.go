package integration

import (
	"strings"
	"testing"
)

// A single Markdown or text upload and the entry of an import are the same thing: a version that waits with its text for the file that
// is that text (ADR-0001 D81, the consistency decision).
func (c *conv) textDoc(who, path, text string) string {
	c.t.Helper()
	d := kbDoc("", "kb://me/"+path, "", text)
	delete(d, "source")
	d["awaitsOriginal"] = true
	return c.e.must(201, "POST", "/v1/knowledge/documents", who, d)["documentId"].(string)
}

func TestASingleMarkdownUploadDedupesLikeAnImportEntry(t *testing.T) {
	c := newConv(t)
	text := "# Policy\nThe ZqxPolicy rule is five days.\n"
	a := c.textDoc("bob", "a.md", text)
	if st, out := c.putRaw("bob", a, "text/markdown", text); st != 200 || out["status"] != "active" || out["original"] == nil || duplicateOf(out) != nil {
		t.Fatalf("a first upload activates: %d %v", st, out)
	}
	b := c.textDoc("bob", "copy/b.md", text)
	st, out := c.putRaw("bob", b, "text/markdown", text)
	if st != 200 || duplicateOf(out)["documentId"] != a {
		t.Fatalf("the same file again is an alias: %d %v", st, out)
	}
	if got := aliasesOf(c.doc("bob", a)); len(got) != 1 {
		t.Fatalf("aliases %v", got)
	}
	other := "# Other\nZqxOther text.\n"
	d := c.textDoc("bob", "c.txt", other)
	if st, out := c.putRaw("bob", d, "text/plain", other); st != 200 || out["status"] != "active" || duplicateOf(out) != nil {
		t.Fatalf("a different file is a document: %d %v", st, out)
	}
	if len(c.hits("bob", "ZqxPolicy")) != 1 || len(c.hits("bob", "ZqxOther")) != 1 {
		t.Fatal("each text is searchable once")
	}
	// the same without conversion on the service: the file is its own text
	c.e.store.Conversion.Enabled = false
	f := c.textDoc("bob", "f.md", "# F\nZqxNoConv text\n")
	if st, out := c.putRaw("bob", f, "text/markdown", "# F\nZqxNoConv text\n"); st != 200 || out["status"] != "active" {
		t.Fatalf("no conversion: %d %v", st, out)
	}
	// but a version that waits for a PDF cannot be given one when nothing converts
	g := c.textDoc("bob", "g.md", "# G\nZqxG text\n")
	if st, _ := c.putRaw("bob", g, mediaPDF, "%PDF-1.4 nothing"); st != 503 {
		t.Fatalf("a PDF with no conversion: %d", st)
	}
}

func TestTheOriginalMustBeTheSuppliedText(t *testing.T) {
	c := newConv(t)
	id := c.textDoc("bob", "a.md", "# A\nZqxSupplied text\n")
	st, out := c.putRaw("bob", id, "text/markdown", "# A\nZqxChanged text\n")
	if st != 422 || errCode(out) != "TEXT_MISMATCH" {
		t.Fatalf("%d %v", st, out)
	}
	if d := c.doc("bob", id); d["status"] != "pending" || d["original"] != nil {
		t.Fatalf("the version still waits: %v", d)
	}
	if st, out := c.putRaw("bob", id, "text/markdown", "# A\nZqxSupplied text\n"); st != 200 || out["status"] != "active" {
		t.Fatalf("%d %v", st, out)
	}
}

func TestAPendingTextVersionIsNotSearchedUntilItIsActivated(t *testing.T) {
	c := newConv(t)
	text := "# W\nZqxWaiting text\n"
	id := c.textDoc("bob", "w.md", text)
	if d := c.doc("bob", id); d["status"] != "pending" || len(c.hits("bob", "ZqxWaiting")) != 0 {
		t.Fatalf("pending and not searched: %v", d["status"])
	}
	c.putRaw("bob", id, "text/markdown", text)
	if len(c.hits("bob", "ZqxWaiting")) != 1 {
		t.Fatal("searched once it is active")
	}
	// a duplicate never becomes searchable
	dup := c.textDoc("bob", "w2.md", text)
	c.putRaw("bob", dup, "text/markdown", text)
	if len(c.hits("bob", "ZqxWaiting")) != 1 || strings.Contains(c.doc("bob", dup)["status"].(string), "active") {
		t.Fatal("the duplicate is not searched")
	}
}

func TestAPendingTextVersionCountsAgainstTheQuotaAsAnImportEntryDoes(t *testing.T) {
	c := newConv(t)
	c.e.store.Knowledge.PersonalQuotaDocuments = 2
	c.textDoc("bob", "1.md", "# 1\none\n")
	c.textDoc("bob", "2.md", "# 2\ntwo\n")
	d := kbDoc("", "kb://me/3.md", "", "# 3\nthree\n")
	delete(d, "source")
	d["awaitsOriginal"] = true
	c.e.must(429, "POST", "/v1/knowledge/documents", "bob", d)
	// and a duplicate gives its place back
	c.putRaw("bob", c.firstDoc("1.md"), "text/markdown", "# 1\none\n")
	two := c.firstDoc("2.md")
	c.putRaw("bob", two, "text/markdown", "# 1\none\n") // not its text: refused, it keeps waiting and keeps its place
	c.e.must(429, "POST", "/v1/knowledge/documents", "bob", d)
}
