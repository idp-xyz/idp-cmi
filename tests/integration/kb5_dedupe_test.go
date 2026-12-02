package integration

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/authorization"
	"idp-cmi/internal/convert/convtest"
)

// putRaw stores the original and returns the status and the decoded body (the document, or duplicateOf).
func (c *conv) putRaw(who, id, media, body string) (int, map[string]any) {
	c.t.Helper()
	st, _, raw := c.e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", who, media, []byte(body))
	return st, decodeBody(c.t, raw)
}

func duplicateOf(out map[string]any) map[string]any {
	d, _ := out["duplicateOf"].(map[string]any)
	return d
}

func aliasesOf(d map[string]any) []string {
	var out []string
	list, _ := d["aliases"].([]any) // absent when there is none
	for _, a := range list {
		out = append(out, a.(string))
	}
	return out
}

func (c *conv) tag(name string) {
	c.output(name, convtest.Output{Markdown: "# " + name + "\nThe " + name + " text ZqxD" + name + " is here.\n"})
}

func TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias(t *testing.T) {
	c := newConv(t)
	c.tag("GRAPES")
	a := c.stub("bob", "a.pdf", "placeholder a")
	first := c.put("bob", a, mediaPDF, "%PDF-1.4 GRAPES")
	if first["original"] == nil || duplicateOf(first) != nil {
		t.Fatalf("the first upload is the canonical one: %v", first)
	}
	c.drain()

	b := c.stub("bob", "copy/b.pdf", "placeholder b")
	st, out := c.putRaw("bob", b, mediaPDF, "%PDF-1.4 GRAPES")
	d := duplicateOf(out)
	if st != 200 || d == nil || d["documentId"] != a || !strings.HasSuffix(fmt.Sprint(d["uri"]), "/a.pdf") || len(out) != 1 {
		t.Fatalf("an identical upload answers duplicateOf: %d %v", st, out)
	}
	dup := c.doc("bob", b)
	if dup["status"] != "duplicate" || dup["original"] != nil {
		t.Fatalf("the duplicate version ends as duplicate, with no original: %v", dup)
	}
	canon := c.doc("bob", a)
	if got := aliasesOf(canon); len(got) != 1 || !strings.HasSuffix(got[0], "/copy/b.pdf") || got[0] != dup["uri"] {
		t.Fatalf("aliases on the canonical document: %v", canon["aliases"])
	}
	if got := aliasesOf(dup); len(got) != 0 {
		t.Fatalf("the alias has no aliases of its own: %v", got)
	}
	if len(c.mem.Keys()) != 1 {
		t.Fatalf("one original in the store, the duplicate's object is gone: %v", c.mem.Keys())
	}
	var jobs, chunks int
	if err := ownerScan(t, c.e.ownerURL, `SELECT (SELECT count(*) FROM knowledge_conversions WHERE document_id = $1), (SELECT count(*) FROM knowledge_chunks WHERE document_id = $1)`, []any{&jobs, &chunks}, b); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 || chunks != 0 {
		t.Fatalf("a duplicate is not converted or indexed: %d jobs, %d chunks", jobs, chunks)
	}
	var open int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM projection_events WHERE object_id = $1 AND processed_at IS NULL`, &open, b); err != nil || open != 0 {
		t.Fatalf("the queued projection events of a duplicate are retired: %d %v", open, err)
	}
	if st, out := c.putRaw("bob", b, "text/plain", "something else"); st != 409 {
		t.Fatalf("a duplicate version takes no original: %d %v", st, out)
	}
	c.drain()
	if got := c.sb.Calls(); len(got) != 5 {
		t.Fatalf("the sandbox converted once: %v", got)
	}
	if len(c.hits("bob", "ZqxDGRAPES")) != 1 {
		t.Fatal("the text is searchable once")
	}
	if auditCount(c.e, "knowledge.original.duplicate", b) != 1 {
		t.Fatal("the duplicate is audited")
	}
	// the alias table has row-level security, forced
	var on, forced bool
	if err := ownerScan(t, c.e.ownerURL, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'knowledge_aliases'`, []any{&on, &forced}); err != nil || !on || !forced {
		t.Fatalf("knowledge_aliases row security: %v %v %v", on, forced, err)
	}
	// withdrawing the alias takes the alias away
	c.e.must(200, "DELETE", "/v1/knowledge/documents/"+b, "bob", nil)
	if got := aliasesOf(c.doc("bob", a)); len(got) != 0 {
		t.Fatalf("a withdrawn alias is gone: %v", got)
	}
}

func TestIdenticalContentInAnotherBaseIsNotADuplicate(t *testing.T) {
	c := newConv(t)
	c.tag("PEARS")
	c.e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("team-docs", "tenant", "", "handbook", map[string]any{"subjects": []string{"bob"}}, 0, 0))
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 PEARS")
	body := kbDoc("handbook", "kb://team-docs/a.pdf", "team-docs", "placeholder")
	body["awaitsOriginal"] = true
	other := c.e.must(201, "POST", "/v1/knowledge/documents", "bob", body)["documentId"].(string)
	st, out := c.putRaw("bob", other, mediaPDF, "%PDF-1.4 PEARS")
	if st != 200 || duplicateOf(out) != nil || out["original"] == nil {
		t.Fatalf("the same bytes in another base are their own document: %d %v", st, out)
	}
	if got := aliasesOf(c.doc("bob", a)); len(got) != 0 {
		t.Fatalf("no alias across bases: %v", got)
	}
}

func TestConcurrentIdenticalUploadsBecomeCanonicalOnlyOnce(t *testing.T) {
	c := newConv(t)
	c.tag("PLUMS")
	const n = 8
	ids := make([]string, n)
	for i := range ids {
		ids[i] = c.stub("bob", fmt.Sprintf("race/%d.pdf", i), "placeholder")
	}
	results := make([]map[string]any, n)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// through the store: the API lets one caller send two originals at a time, and this is about the database deciding
			res, err := c.e.store.PutOriginalOrDuplicate(t.Context(), c.e.tenantA, ids[i], postgres.Visibility{Subject: "bob", Roles: []string{authorization.RoleWriter}, Ceiling: "restricted"}, mediaPDF, strings.NewReader("%PDF-1.4 PLUMS"))
			if err != nil {
				t.Errorf("upload %d: %v", i, err)
				return
			}
			results[i] = map[string]any{}
			if res.Duplicate != nil {
				results[i]["duplicateOf"] = map[string]any{"documentId": res.Duplicate.DocumentID, "uri": res.Duplicate.URI}
			}
		}()
	}
	wg.Wait()
	canonical, canonicalID := 0, ""
	for i, r := range results {
		if r != nil && duplicateOf(r) == nil {
			canonical++
			canonicalID = ids[i]
		}
	}
	if canonical != 1 {
		t.Fatalf("exactly one upload becomes canonical, %d did: %v", canonical, results)
	}
	for i, r := range results {
		if ids[i] != canonicalID && (r == nil || duplicateOf(r)["documentId"] != canonicalID) {
			t.Fatalf("upload %d is a duplicate of the canonical one: %v", i, r)
		}
	}
	if len(c.mem.Keys()) != 1 {
		t.Fatalf("one original: %v", c.mem.Keys())
	}
	var stored int
	if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM knowledge_documents WHERE original_sha256 IS NOT NULL`, &stored); err != nil || stored != 1 {
		t.Fatalf("one version holds the original: %d %v", stored, err)
	}
	if got := aliasesOf(c.doc("bob", canonicalID)); len(got) != n-1 {
		t.Fatalf("the others are aliases: %v", got)
	}
}

func TestAReuploadToTheSameURIIsNotADuplicate(t *testing.T) {
	c := newConv(t)
	c.tag("FIGS")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 FIGS")
	c.drain()
	again := c.stub("bob", "a.pdf", "placeholder two") // version 2 of the same uri
	st, out := c.putRaw("bob", again, mediaPDF, "%PDF-1.4 FIGS")
	if st != 200 || duplicateOf(out) != nil || out["status"] != "pending" || out["version"].(float64) != 2 {
		t.Fatalf("the same uri keeps the existing rule: the same original is converted again for the new version: %d %v", st, out)
	}
	c.drain()
	if got := aliasesOf(c.doc("bob", again)); len(got) != 0 {
		t.Fatal(got)
	}
	// a new version of a uri that has content of its own is a version, even when its bytes equal another document's
	c.tag("LIMES")
	other := c.stub("bob", "other.pdf", "placeholder")
	c.put("bob", other, mediaPDF, "%PDF-1.4 LIMES")
	c.drain()
	v2 := c.stub("bob", "other.pdf", "placeholder")
	if st, out := c.putRaw("bob", v2, mediaPDF, "%PDF-1.4 FIGS"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("a uri with content of its own is not turned into an alias: %d %v", st, out)
	}
}

func TestDifferentContentToAnAliasURIDissolvesTheAlias(t *testing.T) {
	c := newConv(t)
	c.tag("DATES")
	c.tag("KIWIS")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 DATES")
	c.drain()
	b := c.stub("bob", "alias.pdf", "placeholder")
	if st, out := c.putRaw("bob", b, mediaPDF, "%PDF-1.4 DATES"); st != 200 || duplicateOf(out) == nil {
		t.Fatalf("%d %v", st, out)
	}
	// the same content to the alias uri again: still an alias
	b2 := c.stub("bob", "alias.pdf", "placeholder")
	if st, out := c.putRaw("bob", b2, mediaPDF, "%PDF-1.4 DATES"); st != 200 || duplicateOf(out) == nil {
		t.Fatalf("the same content to an alias uri: %d %v", st, out)
	}
	if got := aliasesOf(c.doc("bob", a)); len(got) != 1 {
		t.Fatalf("one alias for the uri: %v", got)
	}
	// different content: the alias is dissolved and the upload is a document like any other
	b3 := c.stub("bob", "alias.pdf", "placeholder")
	st, out := c.putRaw("bob", b3, mediaPDF, "%PDF-1.4 KIWIS")
	if st != 200 || duplicateOf(out) != nil || out["original"] == nil {
		t.Fatalf("different content to an alias uri: %d %v", st, out)
	}
	if got := aliasesOf(c.doc("bob", a)); len(got) != 0 {
		t.Fatalf("the alias is dissolved: %v", got)
	}
	c.drain()
	if d := c.doc("bob", b3); d["status"] != "active" {
		t.Fatalf("the new document is converted and current: %v", d)
	}
}

func TestADuplicateReleasesItsQuota(t *testing.T) {
	c := newConv(t)
	c.e.store.Knowledge.PersonalQuotaDocuments = 2
	c.tag("OATS")
	c.tag("RYE")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 OATS")
	b := c.stub("bob", "b.pdf", "placeholder") // two documents: the base is full
	c.e.must(429, "POST", "/v1/knowledge/documents", "bob", kbDocAwaiting("member-notes", "kb://me/c.pdf"))
	if st, out := c.putRaw("bob", b, mediaPDF, "%PDF-1.4 OATS"); st != 200 || duplicateOf(out) == nil {
		t.Fatalf("%d %v", st, out)
	}
	cc := c.stub("bob", "c.pdf", "placeholder") // the duplicate no longer counts: there is room again
	c.put("bob", cc, mediaPDF, "%PDF-1.4 RYE")
	c.e.must(429, "POST", "/v1/knowledge/documents", "bob", kbDocAwaiting("member-notes", "kb://me/d.pdf"))
}

func kbDocAwaiting(source, uri string) map[string]any {
	d := kbDoc(source, uri, "", "placeholder")
	d["awaitsOriginal"] = true
	return d
}

func TestErasingTheCanonicalDocumentTakesItsAliasesWithIt(t *testing.T) {
	c := newConv(t)
	c.tag("ONYX")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 ONYX")
	c.drain()
	b := c.stub("bob", "alias-name.pdf", "placeholder")
	c.putRaw("bob", b, mediaPDF, "%PDF-1.4 ONYX")
	c.e.must(201, "POST", "/api/v1/erasures", "alice", map[string]any{"documentIds": []string{a}, "reason": "erase the canonical"})
	if n, err := c.e.store.Purge(t.Context(), c.e.tenantA, 5); err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	var aliases, titled int
	if err := ownerScan(t, c.e.ownerURL, `SELECT (SELECT count(*) FROM knowledge_aliases), (SELECT count(*) FROM knowledge_documents WHERE id = $1 AND title <> '[erased]')`, []any{&aliases, &titled}, b); err != nil {
		t.Fatal(err)
	}
	if aliases != 0 || titled != 0 {
		t.Fatalf("the alias rows are gone and the alias version is erased too: %d aliases, %d alias versions still named", aliases, titled)
	}
}

// Only a document that is current holds content others can be copies of: a replaced version, a withdrawn one do not.
func TestOnlyACurrentDocumentCanBeWhatAnUploadDuplicates(t *testing.T) {
	c := newConv(t)
	c.tag("OLDX")
	c.tag("NEWY")
	c.tag("GONEZ")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 OLDX")
	c.drain()
	a2 := c.stub("bob", "a.pdf", "placeholder") // version 2 replaces version 1 for good
	c.put("bob", a2, mediaPDF, "%PDF-1.4 NEWY")
	c.drain()
	b := c.stub("bob", "b.pdf", "placeholder")
	if st, out := c.putRaw("bob", b, mediaPDF, "%PDF-1.4 OLDX"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("the bytes of a replaced version are not held by anything current: %d %v", st, out)
	}
	g := c.stub("bob", "gone.pdf", "placeholder")
	c.put("bob", g, mediaPDF, "%PDF-1.4 GONEZ")
	c.drain()
	c.e.must(200, "DELETE", "/v1/knowledge/documents/"+g, "bob", nil)
	h := c.stub("bob", "h.pdf", "placeholder")
	if st, out := c.putRaw("bob", h, mediaPDF, "%PDF-1.4 GONEZ"); st != 200 || duplicateOf(out) != nil {
		t.Fatalf("a withdrawn document holds nothing: %d %v", st, out)
	}
	// and what is current is: the new version's bytes elsewhere are a duplicate of version 2
	k := c.stub("bob", "k.pdf", "placeholder")
	if st, out := c.putRaw("bob", k, mediaPDF, "%PDF-1.4 NEWY"); st != 200 || duplicateOf(out)["documentId"] != a2 {
		t.Fatalf("the current version's bytes: %d %v", st, out)
	}
}

// A uri that was an alias and now gets a version with text of its own is a document.
func TestATextVersionAtAnAliasURIDissolvesTheAlias(t *testing.T) {
	c := newConv(t)
	c.tag("SAGE")
	a := c.stub("bob", "a.pdf", "placeholder")
	c.put("bob", a, mediaPDF, "%PDF-1.4 SAGE")
	c.drain()
	b := c.stub("bob", "alias.pdf", "placeholder")
	if st, out := c.putRaw("bob", b, mediaPDF, "%PDF-1.4 SAGE"); st != 200 || duplicateOf(out) == nil {
		t.Fatalf("%d %v", st, out)
	}
	c.plain("bob", "alias.pdf", "now a document with its own words ZqxOwnWords")
	if got := aliasesOf(c.doc("bob", a)); len(got) != 0 {
		t.Fatalf("the alias is dissolved: %v", got)
	}
}
