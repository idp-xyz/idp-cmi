package integration

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// A direct create into the personal base needs no source: the base's own, or - when there is no base yet - the first user source.
func TestAPersonalCreateWithoutASourceUsesThePersonalBaseDefault(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	post := func(who, path string) (int, map[string]any) {
		d := kbDoc("", "kb://me/"+path, "", "# T\ntext "+path+"\n")
		delete(d, "source")
		return e.call("POST", "/v1/knowledge/documents", who, d)
	}
	st, d := post("bob", "x.md")
	if st != 201 || d["source"] != "member-notes" || !strings.HasPrefix(fmt.Sprint(d["knowledgeBase"]), "personal-bob-") || !strings.HasPrefix(fmt.Sprint(d["uri"]), "kb://personal-bob-") {
		t.Fatalf("%d %v", st, d)
	}
	// a user source that sorts first is the default for a base that is created now; a base that exists keeps its own
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "aaa-notes", "displayName": "AAA", "kind": "user", "trust": "informational"})
	if st, d := post("carol", "y.md"); st != 201 || d["source"] != "aaa-notes" {
		t.Fatalf("the first user source by name: %d %v", st, d)
	}
	if st, d := post("bob", "z.md"); st != 201 || d["source"] != "member-notes" {
		t.Fatalf("an existing base keeps its source: %d %v", st, d)
	}
	// a source that is named still has to be the base's
	if st, _ := e.call("POST", "/v1/knowledge/documents", "bob", kbDoc("aaa-notes", "kb://me/w.md", "", "# W\ntext\n")); st != 422 {
		t.Fatalf("another source than the base's: %d", st)
	}
	// no user source at all: 422, and nothing is created
	if st, _ := func() (int, map[string]any) {
		d := kbDoc("", "kb://me/q.md", "", "# Q\ntext\n")
		delete(d, "source")
		return e.call("POST", "/v1/knowledge/documents", "erin", d)
	}(); st != 422 {
		t.Fatalf("a tenant without a user source: %d", st)
	}
}

type memberBase struct {
	kind, source, status string
	write, manage        bool
}

func memberBases(e *env, who string) map[string]memberBase {
	e.t.Helper()
	out := map[string]memberBase{}
	for _, x := range e.must(200, "GET", "/v1/knowledge/bases", who, nil)["knowledgeBases"].([]any) {
		m := x.(map[string]any)
		if m["displayName"] == "" || m["displayName"] == nil {
			e.t.Fatalf("displayName: %v", m)
		}
		out[m["name"].(string)] = memberBase{kind: m["scope"].(map[string]any)["kind"].(string), source: m["source"].(string), status: m["status"].(string), write: m["canWrite"].(bool), manage: m["canManage"].(bool)}
	}
	return out
}

func TestMemberRouteListsBasesWithWhatTheCallerMayDo(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	if err := e.addUser("eve"); err != nil {
		t.Fatal(err)
	}
	e.must(200, "PUT", "/api/v1/units", "alice", map[string]any{"kind": "team", "id": "lane", "displayName": "Lane", "members": []string{"bob"}, "roles": []string{}})
	e.must(200, "PUT", "/api/v1/units", "alice", map[string]any{"kind": "team", "id": "ops", "displayName": "Ops", "members": []string{"dan"}, "roles": []string{}})
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ent", "tenant", "", "handbook", map[string]any{"subjects": []string{"eve"}}, 0, 0))
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("fin-ent", "tenant", "", "handbook", map[string]any{"roles": []string{"finance"}}, 0, 0))
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("lane-docs", "team", "lane", "handbook", map[string]any{"subjects": []string{"bob"}}, 0, 0))
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("ops-docs", "team", "ops", "handbook", map[string]any{"roles": []string{"finance"}}, 0, 0))
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("old-docs", "tenant", "", "handbook", nil, 0, 0))
	e.must(200, "POST", "/api/v1/knowledge/bases/old-docs/archive", "alice", nil)
	for _, who := range []string{"bob", "carol"} {
		personalDoc(e, who, "seed")
	}
	bob, carol := ownBase(e, "bob"), ownBase(e, "carol")

	want := map[string]map[string]memberBase{
		"alice": {"ent": {"tenant", "handbook", "active", true, true}, "fin-ent": {"tenant", "handbook", "active", true, true}, "lane-docs": {"team", "handbook", "active", true, true},
			"ops-docs": {"team", "handbook", "active", true, true}, "old-docs": {"tenant", "handbook", "archived", false, true}},
		"bob": {"ent": {"tenant", "handbook", "active", false, false}, "fin-ent": {"tenant", "handbook", "active", false, false}, "lane-docs": {"team", "handbook", "active", true, true},
			bob: {"subject", "member-notes", "active", true, false}},
		"carol": {"ent": {"tenant", "handbook", "active", false, false}, "fin-ent": {"tenant", "handbook", "active", false, false}, carol: {"subject", "member-notes", "active", true, false}},
		"dan":   {"ent": {"tenant", "handbook", "active", false, false}, "fin-ent": {"tenant", "handbook", "active", false, false}, "ops-docs": {"team", "handbook", "active", true, true}},
		// eve is named a manager of the enterprise base: an enterprise base is written by administrators, so she may not, and she manages nothing
		"eve": {"ent": {"tenant", "handbook", "active", false, false}, "fin-ent": {"tenant", "handbook", "active", false, false}},
	}
	for who, w := range want {
		got := memberBases(e, who)
		if fmt.Sprint(got) != fmt.Sprint(w) {
			var gk, wk []string
			for k := range got {
				gk = append(gk, k)
			}
			for k := range w {
				wk = append(wk, k)
			}
			sort.Strings(gk)
			sort.Strings(wk)
			t.Errorf("%s: got %v\n want %v\n (names %v / %v)", who, got, w, gk, wk)
		}
	}
	// another tenant sees none of this
	for name := range memberBases(e, "erin") {
		t.Errorf("another tenant sees %s", name)
	}
	e.must(401, "GET", "/v1/knowledge/bases", "nobody", nil)
}

func TestMemberDocumentListFiltersAreSQLPredicates(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	e.must(200, "PUT", "/api/v1/units", "alice", map[string]any{"kind": "team", "id": "lane", "displayName": "Lane", "members": []string{"bob"}, "roles": []string{}})
	e.must(201, "POST", "/api/v1/knowledge/bases", "alice", kbBase("lane-docs", "team", "lane", "handbook", map[string]any{"subjects": []string{"bob"}}, 0, 0))
	post := func(uri, base, source, docType, owner string) string {
		d := kbDoc(source, uri, base, "# T\ntext "+uri+"\n")
		if docType != "" {
			d["docType"] = docType
		}
		if owner != "" {
			d["owner"] = owner
		}
		return e.must(201, "POST", "/v1/knowledge/documents", "bob", d)["documentId"].(string)
	}
	a := post("kb://me/a.md", "", "member-notes", "policy", "bob")
	b := post("kb://me/b.md", "", "member-notes", "note", "carol")
	c := post("kb://me/c.md", "", "member-notes", "", "")
	e.must(200, "DELETE", "/v1/knowledge/documents/"+c, "bob", nil)
	var lane []string
	for i := 0; i < 3; i++ {
		lane = append(lane, post(fmt.Sprintf("kb://lane-docs/l%d.md", i), "lane-docs", "handbook", "policy", "bob"))
	}
	ids := func(q string) string {
		var out []string
		for _, x := range e.must(200, "GET", "/v1/knowledge/documents"+q, "bob", nil)["documents"].([]any) {
			out = append(out, x.(map[string]any)["documentId"].(string))
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	set := func(x ...string) string { sort.Strings(x); return strings.Join(x, ",") }
	laneSet := set(lane...)
	for q, want := range map[string]string{
		"?knowledgeBase=me":                                set(a, b, c),
		"?knowledgeBase=lane-docs":                         laneSet,
		"?knowledgeBase=me&status=active":                  set(a, b),
		"?status=revoked":                                  c,
		"?docType=policy&knowledgeBase=me":                 a,
		"?docType=policy":                                  set(append([]string{a}, lane...)...),
		"?knowledgeBase=me&owner=me":                       set(a),
		"?knowledgeBase=me&docType=note&owner=me":          "",
		"?knowledgeBase=nowhere":                           "",
		"?knowledgeBase=me&reviewOverdue=true":             "",
		"?knowledgeBase=lane-docs&owner=me&docType=policy": laneSet,
	} {
		if got := ids(q); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
	// limit applies after the filters: the newest documents of the other base do not crowd the personal one out
	if got := ids("?knowledgeBase=me&limit=1"); got != c {
		t.Errorf("limit after filtering: %s", got)
	}
	if got := ids("?knowledgeBase=me&docType=policy&limit=1"); got != a {
		t.Errorf("limit after filtering: %s", got)
	}
	// another member's personal base is not listed by naming it
	personalDoc(e, "carol", "mine")
	if got := ids("?knowledgeBase=" + ownBase(e, "carol")); got != "" {
		t.Errorf("another member's base: %s", got)
	}
	for _, q := range []string{"?status=bogus", "?docType=Not_A_Type", "?knowledgeBase=Bad%20Name!", "?owner=carol", "?reviewOverdue=maybe"} {
		e.must(422, "GET", "/v1/knowledge/documents"+q, "bob", nil)
	}
}
