package integration

import (
	"fmt"
	"strings"
	"testing"
)

// A database error in a lookup is not "there is no such thing" (ADR-0001 D99). HOST takes a 409 on a write as "already written" and does not
// try again, so a lookup of the source that failed for a moment used to lose the memory.
func TestADatabaseErrorIsNotAnUnregisteredSource(t *testing.T) {
	e := newEnv(t)
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "assistant", "displayName": "Assistant", "kind": "agent", "trust": "informational"})
	record := func(source string) map[string]any {
		return memory(source, "r1", "subject", "carol", "likes tea", "internal", e.now)
	}
	fact := func(source string) map[string]any {
		b := record(source)
		b["key"], b["value"] = "drink", "tea"
		delete(b, "kind")
		return b
	}
	for path, body := range map[string]func(string) map[string]any{"/v1/memory/records": record, "/v1/memory/facts": fact} {
		if st, out := e.call("POST", path, "bob", body("nobody-knows")); st != 409 || errCode(out) != "CONFLICT" || !strings.Contains(fmt.Sprint(out), "source nobody-knows is not registered") {
			t.Errorf("%s, a source that is not registered: %d %v, want 409 CONFLICT", path, st, out)
		}
	}
	// The service may not read the table of the sources: PostgreSQL refuses that one query. The queries before it in a write read the
	// tenant's policy and (a fact) memory_records, never sources, so the first statement that fails is the lookup.
	sqlAsOwner(t, e, `REVOKE SELECT ON sources FROM idp_cmi_app`)
	for path, body := range map[string]func(string) map[string]any{"/v1/memory/records": record, "/v1/memory/facts": fact} {
		if st, out := e.call("POST", path, "bob", body("assistant")); st != 500 || errCode(out) != "INTERNAL" {
			t.Errorf("%s, the lookup of the source fails: %d %v, want 500 INTERNAL", path, st, out)
		}
	}
	sqlAsOwner(t, e, `GRANT SELECT ON sources TO idp_cmi_app`)
	e.must(201, "POST", "/v1/memory/records", "bob", record("assistant")) // the same request, tried again
	e.must(201, "POST", "/v1/memory/facts", "bob", fact("assistant"))
}

// The same in a revocation with If-Match: the version is read to tell "someone changed it" (409) from "there is nothing to revoke" (404).
func TestADatabaseErrorIsNotAMissingRecordInARevocation(t *testing.T) {
	e := newEnv(t)
	e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "assistant", "displayName": "Assistant", "kind": "agent", "trust": "informational"})
	id := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r1", "subject", "carol", "likes tea", "internal", e.now))["recordId"].(string)
	revoke := func(id string) (int, map[string]any) {
		return e.call("POST", "/v1/memory/revoke", "alice", map[string]any{"recordId": id, "reason": "r"}, "If-Match", "7")
	}
	if st, out := revoke(id); st != 409 || errCode(out) != "CONFLICT" {
		t.Errorf("another version: %d %v, want 409", st, out)
	}
	if st, out := revoke("11111111-2222-4333-8444-555555555555"); st != 404 || errCode(out) != "NOT_FOUND" {
		t.Errorf("no such record: %d %v, want 404", st, out)
	}
	// a policy that raises for that one statement: the UPDATE before it reads the same column, so no privilege tells the two apart
	sqlAsOwner(t, e, `CREATE FUNCTION fail_the_version_lookup() RETURNS boolean LANGUAGE plpgsql AS $$
		BEGIN IF current_query() LIKE 'SELECT version FROM memory_records%' THEN RAISE EXCEPTION 'the lookup fails'; END IF; RETURN true; END $$`)
	sqlAsOwner(t, e, `CREATE POLICY fail_the_version_lookup ON memory_records AS RESTRICTIVE FOR SELECT USING (fail_the_version_lookup())`)
	if st, out := revoke(id); st != 500 || errCode(out) != "INTERNAL" {
		t.Errorf("the lookup of the version fails: %d %v, want 500 INTERNAL", st, out)
	}
}

// The same lookup in the other three places that write under a source: a connector, a knowledge base and a document.
func TestADatabaseErrorIsNotAnUnregisteredSourceInTheOtherRoutes(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	routes := map[string]func(source string) map[string]any{
		"/api/v1/connectors": func(source string) map[string]any {
			return map[string]any{"source": source, "name": "site", "kind": "http-manifest", "config": map[string]any{"url": "http://127.0.0.1:9/manifest.json", "baseUrl": "http://127.0.0.1:9", "sensitivity": "internal", "acl": map[string]any{}}}
		},
		"/api/v1/knowledge/bases": func(source string) map[string]any { return kbBase("team-handbook", "tenant", "", source, nil, 0, 0) },
		"/api/v1/knowledge/documents": func(source string) map[string]any {
			return kbDoc(source, "handbook://lookup", "", "a clause")
		},
	}
	for path, body := range routes {
		if st, out := e.call("POST", path, "alice", body("nobody-knows")); st != 409 || errCode(out) != "CONFLICT" || !strings.Contains(fmt.Sprint(out), "source nobody-knows is not registered") {
			t.Errorf("%s, a source that is not registered: %d %v, want 409 CONFLICT", path, st, out)
		}
	}
	sqlAsOwner(t, e, `REVOKE SELECT ON sources FROM idp_cmi_app`) // no query before the lookup reads the table
	for path, body := range routes {
		if st, out := e.call("POST", path, "alice", body("handbook")); st != 500 || errCode(out) != "INTERNAL" {
			t.Errorf("%s, the lookup of the source fails: %d %v, want 500 INTERNAL", path, st, out)
		}
	}
	sqlAsOwner(t, e, `GRANT SELECT ON sources TO idp_cmi_app`)
	for path, body := range routes {
		e.must(201, "POST", path, "alice", body("handbook")) // the same request, tried again
	}
}
