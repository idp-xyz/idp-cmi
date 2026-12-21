package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/convert/convtest"
)

// Batch 5 (ADR-0001 D95): a version that waits for its original and has seen no activity for pendingTTL is withdrawn by the
// sweeper. Time is moved in the database (created_at and the job's times are set into the past), never waited for.

const ttl = 7 * 24 * time.Hour

// age moves a version's own time and its jobs' times into the past by d.
func age(t *testing.T, c *conv, id string, d time.Duration) {
	t.Helper()
	iv := fmt.Sprintf("%d seconds", int(d.Seconds()))
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_documents SET created_at = now() - $2::interval WHERE id = $1`, id, iv)
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_conversions SET created_at = now() - $2::interval, updated_at = now() - $2::interval,
		finished_at = CASE WHEN finished_at IS NULL THEN NULL ELSE now() - $2::interval END WHERE document_id = $1`, id, iv)
}

func statusOf(t *testing.T, c *conv, id string) string {
	t.Helper()
	var s string
	if err := ownerQuery(t, c.e.ownerURL, `SELECT status FROM knowledge_documents WHERE id = $1`, &s, id); err != nil {
		t.Fatal(err)
	}
	return s
}

func reap(t *testing.T, c *conv) int {
	t.Helper()
	n, err := c.e.store.ReapPending(context.Background(), ttl)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func ownerCount(t *testing.T, c *conv, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := ownerQuery(t, c.e.ownerURL, sql, &n, args...); err != nil {
		t.Fatal(err)
	}
	return n
}

// P2: the member has just stored the original (the job is just queued): the version's own creation time is old, the activity is new.
func TestAVersionWhoseOriginalJustArrivedIsKept(t *testing.T) {
	c := newConv(t)
	waiting := c.stub("bob", "waiting", "placeholder ZqxP2Waiting")
	arrived := c.stub("bob", "arrived", "placeholder ZqxP2Arrived")
	age(t, c, waiting, 10*24*time.Hour)
	age(t, c, arrived, 10*24*time.Hour)
	c.put("bob", arrived, mediaPDF, "%PDF-1.4 P2") // the original is stored now: a job is queued now
	if n := reap(t, c); n != 1 {
		t.Fatalf("exactly the one that has seen nothing is withdrawn, got %d", n)
	}
	if statusOf(t, c, waiting) != "revoked" || statusOf(t, c, arrived) != "pending" {
		t.Fatalf("waiting %s, arrived %s", statusOf(t, c, waiting), statusOf(t, c, arrived))
	}
}

// P2, the other times of the job: a job that ended a moment ago keeps the version too (it may be retried by hand).
func TestAVersionWhoseJobJustFailedIsKept(t *testing.T) {
	c := newConv(t)
	id := c.stub("bob", "failed", "placeholder ZqxP2Failed")
	c.put("bob", id, mediaPDF, "%PDF-1.4 UNKNOWN") // no output is set for the tag: the conversion fails
	c.drain()
	if doc := c.doc("bob", id); doc["status"] != "pending" || ingestOf(doc)["state"] != "failed" {
		t.Fatalf("a failed conversion leaves the version pending: %v", doc)
	}
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_documents SET created_at = now() - interval '10 days' WHERE id = $1`, id)
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_conversions SET created_at = now() - interval '10 days' WHERE document_id = $1`, id) // finished_at and updated_at are recent
	if n := reap(t, c); n != 0 || statusOf(t, c, id) != "pending" {
		t.Fatalf("a job that ended just now is activity: %d, %s", n, statusOf(t, c, id))
	}
	age(t, c, id, 10*24*time.Hour)
	if n := reap(t, c); n != 1 || statusOf(t, c, id) != "revoked" {
		t.Fatalf("after a week of nothing it goes: %d, %s", n, statusOf(t, c, id))
	}
}

// P3: a conversion that runs (a live lease) and is only slow keeps the version; a lease that lapsed does not.
func TestAVersionBeingConvertedIsKept(t *testing.T) {
	c := newConv(t)
	id := c.stub("bob", "slow", "placeholder ZqxP3")
	c.put("bob", id, mediaPDF, "%PDF-1.4 P3")
	age(t, c, id, 10*24*time.Hour)
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_conversions SET state = 'running', lease_owner = 'w', lease_until = now() + interval '10 minutes' WHERE document_id = $1`, id)
	if n := reap(t, c); n != 0 || statusOf(t, c, id) != "pending" {
		t.Fatalf("a running job with a live lease keeps the version: %d, %s", n, statusOf(t, c, id))
	}
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_conversions SET lease_until = now() - interval '1 minute' WHERE document_id = $1`, id)
	if n := reap(t, c); n != 1 || statusOf(t, c, id) != "revoked" {
		t.Fatalf("a lease that lapsed protects nothing: %d, %s", n, statusOf(t, c, id))
	}
}

// P4, P7: only a pending version is touched, and not one under erasure. Everything else stays as it was, revision included.
func TestTheReaperTouchesOnlyExpiredPendingVersions(t *testing.T) {
	c := newConv(t)
	type row struct{ name, id, setup string }
	var rows []row
	add := func(name, id, setup string) { rows = append(rows, row{name, id, setup}) }
	add("active", c.plain("bob", "p4-active", "ZqxP4 active"), "")
	old := c.plain("bob", "p4-super", "ZqxP4 first")
	c.plain("bob", "p4-super", "ZqxP4 second")
	add("superseded", old, "")
	add("duplicate", c.stub("bob", "p4-dup", "placeholder"), `UPDATE knowledge_documents SET status = 'duplicate' WHERE id = $1`)
	add("expired", c.plain("bob", "p4-expired", "ZqxP4 expired"), `UPDATE knowledge_documents SET status = 'expired' WHERE id = $1`)
	rev := c.plain("bob", "p4-revoked", "ZqxP4 revoked")
	c.e.must(200, "DELETE", "/v1/knowledge/documents/"+rev, "bob", nil)
	add("revoked", rev, "")
	add("pending under erasure", c.stub("bob", "p4-erasing", "placeholder"), `UPDATE knowledge_documents SET erasure_id = gen_random_uuid() WHERE id = $1`)
	for _, r := range rows {
		if r.setup != "" {
			ownerExec(t, c.e.ownerURL, r.setup, r.id)
		}
		age(t, c, r.id, 400*24*time.Hour)
	}
	type snap struct {
		status   string
		revision int
		by       string
	}
	take := func(id string) snap {
		var s snap
		if err := ownerScan(t, c.e.ownerURL, `SELECT status, revision, coalesce(revoked_by, '') FROM knowledge_documents WHERE id = $1`, []any{&s.status, &s.revision, &s.by}, id); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := map[string]snap{}
	for _, r := range rows {
		before[r.name] = take(r.id)
	}
	target := c.stub("bob", "p4-target", "placeholder")
	age(t, c, target, 10*24*time.Hour)
	if n := reap(t, c); n != 1 {
		t.Fatalf("one version is withdrawn, got %d", n)
	}
	for _, r := range rows {
		if got := take(r.id); got != before[r.name] {
			t.Errorf("%s: was %+v, is %+v", r.name, before[r.name], got)
		}
	}
	if s := take(target); s.status != "revoked" || s.by != "idp-cmi/sweeper" {
		t.Fatalf("the target: %+v", s)
	}
	// the audit: knowledge.revoke, reason pending_expired, the system as the actor, one row
	var subject, reason string
	if err := ownerScan(t, c.e.ownerURL, `SELECT subject, detail->>'reason' FROM audit_events WHERE action = 'knowledge.revoke' AND resource_id = $1`, []any{&subject, &reason}, target); err != nil || subject != "idp-cmi/sweeper" || reason != "pending_expired" {
		t.Fatalf("audit %q %q %v", subject, reason, err)
	}
	if n := ownerCount(t, c, `SELECT count(*) FROM audit_events WHERE action = 'knowledge.revoke'`); n != 2 { // bob's own revoke above and the reaper's
		t.Fatalf("%d revoke events", n)
	}
	var reason2 string
	if err := ownerQuery(t, c.e.ownerURL, `SELECT revoked_reason FROM knowledge_documents WHERE id = $1`, &reason2, target); err != nil || reason2 != "pending_expired" {
		t.Fatalf("revoked_reason %q %v", reason2, err)
	}
	if n := reap(t, c); n != 0 {
		t.Fatalf("nothing is left: %d", n)
	}
}

// P1, the reaper first: a version it has withdrawn is never activated by a conversion that was claimed before.
func TestAConversionNeverActivatesAVersionTheReaperWithdrew(t *testing.T) {
	c := newConv(t)
	c.output("P1A", convtestOutput("# P1A\nZqxP1A text\n"))
	id := c.stub("bob", "p1a", "placeholder")
	c.put("bob", id, mediaPDF, "%PDF-1.4 P1A")
	age(t, c, id, 10*24*time.Hour)
	if n := reap(t, c); n != 1 {
		t.Fatalf("withdrawn: %d", n)
	}
	jobs, err := c.e.store.ClaimConversions(context.Background(), "late", 5)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("the queued job is claimed: %v %v", jobs, err)
	}
	if _, err := c.e.store.CommitConversion(context.Background(), jobs[0], "# P1A\nZqxP1A text\n", cmiInfo()); err != postgres.ErrNotCommittable {
		t.Fatalf("commit must refuse a withdrawn version, got %v", err)
	}
	if statusOf(t, c, id) != "revoked" || len(c.hits("bob", "ZqxP1A")) != 0 {
		t.Fatalf("%s: a withdrawn version stays withdrawn and unsearched", statusOf(t, c, id))
	}
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_conversions SET lease_until = now() - interval '1 minute' WHERE document_id = $1`, id)
	c.drain()
	if statusOf(t, c, id) != "revoked" {
		t.Fatal("the worker must not activate it either")
	}
}

// P1, the other writer first: a transaction that holds the version's row lock (as a commit, an upload of the original or a retry does
// before it changes anything) and has not committed. The reaper skips the row and does not wait for it; when the writer lands, its
// outcome stands. Two connections, no sleeping: the reaper either returns by itself or is seen waiting for a lock in pg_stat_activity.
func TestACommitAndTheReaperNeverBothWin(t *testing.T) {
	for name, tc := range map[string]struct {
		hold string // what the writer does under the lock, uncommitted
		want string // the status the version has when the writer has landed and the reaper has run
		jobs int    // the jobs the writer made
	}{
		"a commit makes the version active":      {`UPDATE knowledge_documents SET status = 'active', revision = revision + 1 WHERE id = $1`, "active", 0},
		"an upload of the original queues a job": {`UPDATE knowledge_documents SET revision = revision + 1 WHERE id = $1`, "pending", 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := newConv(t)
			id := c.stub("bob", "p1", "placeholder")
			age(t, c, id, 10*24*time.Hour)
			ctx := context.Background()
			holder, err := pgx.Connect(ctx, c.e.ownerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close(ctx)
			tx, err := holder.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, tc.hold, id); err != nil {
				t.Fatal(err)
			}
			if tc.jobs > 0 {
				if _, err := tx.Exec(ctx, `INSERT INTO knowledge_conversions (id, tenant_id, document_id, document_version, original_key, original_sha256, media_type, byte_size, requested_by)
					SELECT gen_random_uuid(), tenant_id, id, version, 'k', 'sha256:x', 'application/pdf', 1, 'bob' FROM knowledge_documents WHERE id = $1`, id); err != nil {
					t.Fatal(err)
				}
			}
			type result struct {
				n   int
				err error
			}
			done := make(chan result, 1)
			go func() {
				n, err := c.e.store.ReapPending(ctx, ttl)
				done <- result{n, err}
			}()
			var res result
			waiting := false
		poll:
			for i := 0; i < 600; i++ { // up to a minute: a guard against a hang, not a speed claim
				select {
				case res = <-done:
					break poll
				default:
				}
				var w int
				if err := ownerQuery(t, c.e.ownerURL, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()`, &w); err != nil {
					t.Fatal(err)
				}
				if w > 0 {
					waiting = true
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err := tx.Commit(ctx); err != nil { // the writer lands
				t.Fatal(err)
			}
			if waiting {
				res = <-done
			}
			if res.err != nil {
				t.Fatal(res.err)
			}
			if waiting {
				t.Errorf("the reaper waited for the row lock of a writer in flight instead of skipping it")
			}
			if got := statusOf(t, c, id); got != tc.want {
				t.Fatalf("the writer won and the reaper must not undo it: status %s, wanted %s (the reaper withdrew %d)", got, tc.want, res.n)
			}
			if n := ownerCount(t, c, `SELECT count(*) FROM audit_events WHERE action = 'knowledge.revoke' AND resource_id = $1`, id); n != 0 {
				t.Fatalf("%d revoke events for a version that was not withdrawn", n)
			}
			if tc.want == "active" && (reap(t, c) != 0 || statusOf(t, c, id) != "active") {
				t.Fatal("an active version is not the reaper's, then or later")
			}
			if tc.jobs > 0 && (reap(t, c) != 0 || statusOf(t, c, id) != "pending") {
				t.Fatal("the job the writer made is activity on the next tick as well")
			}
		})
	}
}

// P5: the sweeper role does only what the sweeper does: expire an active version, and (now) withdraw a pending one. Nothing else,
// in rows, columns or states. Each attempt is made as the application's own login role with app.role = 'sweeper'.
func TestTheSweeperRoleCannotChangeAnythingElse(t *testing.T) {
	c := newConv(t)
	active := c.plain("bob", "p5-active", "ZqxP5 active")
	pending := c.stub("bob", "p5-pending", "placeholder")
	super := c.plain("bob", "p5-super", "first")
	c.plain("bob", "p5-super", "second")
	revoked := c.plain("bob", "p5-revoked", "ZqxP5 revoked")
	c.e.must(200, "DELETE", "/v1/knowledge/documents/"+revoked, "bob", nil)
	c.put("bob", pending, mediaPDF, "%PDF-1.4 P5") // a job exists, for the conversions policy
	attempt := func(sql string, args ...any) (int64, error) {
		ctx := context.Background()
		tx, err := c.e.store.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'sweeper', true)`); err != nil {
			t.Fatal(err)
		}
		tag, err := tx.Exec(ctx, sql, args...)
		return tag.RowsAffected(), err
	}
	mustErr := func(name, sql string, args ...any) {
		t.Helper()
		if n, err := attempt(sql, args...); err == nil && n > 0 {
			t.Errorf("%s: the sweeper role changed %d rows", name, n)
		}
	}
	mustErr("an active version withdrawn", `UPDATE knowledge_documents SET status = 'revoked', revoked_at = now(), revision = revision + 1 WHERE id = $1`, active)
	mustErr("a pending version expired", `UPDATE knowledge_documents SET status = 'expired' WHERE id = $1`, pending)
	mustErr("a pending version activated", `UPDATE knowledge_documents SET status = 'active' WHERE id = $1`, pending)
	mustErr("an active version made pending", `UPDATE knowledge_documents SET status = 'pending' WHERE id = $1`, active)
	mustErr("a superseded version revived", `UPDATE knowledge_documents SET status = 'active' WHERE id = $1`, super)
	mustErr("a revoked version revived", `UPDATE knowledge_documents SET status = 'active' WHERE id = $1`, revoked)
	mustErr("a revoked version expired", `UPDATE knowledge_documents SET status = 'expired' WHERE id = $1`, revoked)
	mustErr("the text of an active version changed", `UPDATE knowledge_documents SET title = 'x' WHERE id = $1`, active)
	mustErr("the sensitivity of a pending version lowered while withdrawing it", `UPDATE knowledge_documents SET status = 'revoked', sensitivity = 'public' WHERE id = $1`, pending)
	mustErr("the acl of an active version changed while expiring it", `UPDATE knowledge_documents SET status = 'expired', acl_roles = '{x}' WHERE id = $1`, active)
	mustErr("the tenant of a pending version moved", `UPDATE knowledge_documents SET tenant_id = $2 WHERE id = $1`, pending, c.e.tenantB)
	mustErr("the erasure mark cleared", `UPDATE knowledge_documents SET erasure_id = NULL WHERE id = $1`, pending)
	mustErr("a pending version under erasure withdrawn", `WITH x AS (UPDATE knowledge_documents SET erasure_id = gen_random_uuid() WHERE id = $1 RETURNING id) UPDATE knowledge_documents SET status = 'revoked' WHERE id IN (SELECT id FROM x)`, pending)
	mustErr("a document written", `INSERT INTO knowledge_documents (id, tenant_id, source_id, uri, title, version, content_sha256, byte_size, chunk_count, sensitivity, created_by)
		SELECT gen_random_uuid(), tenant_id, source_id, uri || 'x', title, 1, content_sha256, 1, 1, sensitivity, created_by FROM knowledge_documents WHERE id = $1`, active)
	mustErr("a conversion job changed", `UPDATE knowledge_conversions SET state = 'succeeded' WHERE document_id = $1`, pending)
	mustErr("a conversion job deleted", `DELETE FROM knowledge_conversions WHERE document_id = $1`, pending)
	mustErr("an audit row written without a tenant", `INSERT INTO audit_events (tenant_id, subject, action) VALUES ($1, 'x', 'y')`, c.e.tenantA)
	// what it may do
	if n, err := attempt(`UPDATE knowledge_documents SET status = 'revoked', revoked_at = now(), revoked_by = 'idp-cmi/sweeper', revoked_reason = 'pending_expired', revision = revision + 1 WHERE id = $1 AND status = 'pending'`, pending); err != nil || n != 1 {
		t.Errorf("withdrawing a pending version: %d %v", n, err)
	}
	if n, err := attempt(`UPDATE knowledge_documents SET status = 'expired', revision = revision + 1 WHERE id = $1 AND status = 'active'`, active); err != nil || n != 1 {
		t.Errorf("expiring an active version: %d %v", n, err)
	}
	if n, err := attempt(`SELECT 1 FROM knowledge_conversions WHERE document_id = $1`, pending); err != nil || n != 1 {
		t.Errorf("the sweeper reads the jobs: %d %v", n, err)
	}
	if st := statusOf(t, c, pending); st != "pending" {
		t.Fatalf("the attempts were rolled back: %s", st)
	}
}

// P8: an import that resumes after the reaper withdrew the version its first attempt made does not take that version over: it
// writes a new one (findOrphan looks only at pending and active versions).
func TestAnImportThatResumesAfterTheReaperWritesANewVersion(t *testing.T) {
	c := newConv(t)
	_, impID, _ := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "x.md", data: md("# X\nZqxP8 text\n")}))
	// the first attempt wrote the version (text and all, waiting for its original) and died before it recorded it
	orphan := c.e.must(201, "POST", "/v1/knowledge/documents", "bob", func() map[string]any {
		b := kbDoc("member-notes", "kb://me/x.md", "", "# X\nZqxP8 text\n")
		b["awaitsOriginal"] = true
		return b
	}())["documentId"].(string)
	var uri string
	if err := ownerQuery(t, c.e.ownerURL, `SELECT uri FROM knowledge_documents WHERE id = $1`, &uri, orphan); err != nil {
		t.Fatal(err)
	}
	ownerExec(t, c.e.ownerURL, `UPDATE knowledge_imports SET created_at = now() - interval '20 days', state = 'running', lease_owner = 'dead', lease_until = now() - interval '1 minute', started_at = now() - interval '1 minute' WHERE id = $1`, impID)
	ownerExec(t, c.e.ownerURL, `INSERT INTO knowledge_import_entries (import_id, tenant_id, seq, path, uri) SELECT id, tenant_id, 0, 'x.md', $2 FROM knowledge_imports WHERE id = $1`, impID, uri)
	age(t, c, orphan, 10*24*time.Hour)
	if n := reap(t, c); n != 1 || statusOf(t, c, orphan) != "revoked" {
		t.Fatalf("the orphan is withdrawn: %d %s", n, statusOf(t, c, orphan))
	}
	runImports(t, c.e)
	_, imp := getImport(c.e, "bob", impID)
	en := importEntries(imp)["x.md"]
	if imp["status"] != "done" || en == nil || en["documentId"] == nil || en["documentId"] == orphan {
		t.Fatalf("the entry is a new version, not the withdrawn one: %v", imp)
	}
	if statusOf(t, c, orphan) != "revoked" || statusOf(t, c, en["documentId"].(string)) != "active" || len(c.hits("bob", "ZqxP8")) != 1 {
		t.Fatalf("orphan %s, new %s", statusOf(t, c, orphan), statusOf(t, c, en["documentId"].(string)))
	}
}

// P9: the quota the pending versions held is free again at once.
func TestTheQuotaIsFreedWhenAPendingVersionExpires(t *testing.T) {
	c := newConv(t)
	c.e.store.Knowledge.PersonalQuotaDocuments = 2
	a := c.stub("bob", "q-a", "placeholder a")
	b := c.stub("bob", "q-b", "placeholder b")
	st, out := c.e.call("POST", "/v1/knowledge/documents", "bob", withAwait(kbDoc("member-notes", "kb://me/q-c", "", "third")))
	mustFail(t, st, out, 429, "QUOTA_EXCEEDED")
	age(t, c, a, 10*24*time.Hour)
	age(t, c, b, 10*24*time.Hour)
	if n := reap(t, c); n != 2 {
		t.Fatalf("both are withdrawn, got %d", n)
	}
	c.e.must(201, "POST", "/v1/knowledge/documents", "bob", withAwait(kbDoc("member-notes", "kb://me/q-c", "", "third")))
}

func withAwait(m map[string]any) map[string]any { m["awaitsOriginal"] = true; return m }

// P10: a tick takes at most one batch.
func TestTheReaperTakesAtMostABatch(t *testing.T) {
	if postgres.ReapBatch != 500 {
		t.Fatalf("the batch is 500, not %d", postgres.ReapBatch)
	}
	c := newConv(t)
	c.e.store.ReapBatchSize = 2
	var ids []string
	for i := 0; i < 5; i++ {
		id := c.stub("bob", fmt.Sprintf("b%d", i), "placeholder")
		age(t, c, id, 10*24*time.Hour+time.Duration(i)*time.Hour) // the oldest first
		ids = append(ids, id)
	}
	if n := reap(t, c); n != 2 {
		t.Fatalf("first tick %d", n)
	}
	if n := ownerCount(t, c, `SELECT count(*) FROM knowledge_documents WHERE status = 'pending'`); n != 3 {
		t.Fatalf("%d left", n)
	}
	if reap(t, c) != 2 || reap(t, c) != 1 || reap(t, c) != 0 {
		t.Fatal("the rest follows, a batch at a time")
	}
}

// The rule is off for a ttl of 0, and a replica that asks for less than the range does nothing harmful.
func TestAZeroTTLWithdrawsNothing(t *testing.T) {
	c := newConv(t)
	id := c.stub("bob", "off", "placeholder")
	age(t, c, id, 400*24*time.Hour)
	if n, err := c.e.store.ReapPending(context.Background(), 0); err != nil || n != 0 || statusOf(t, c, id) != "pending" {
		t.Fatalf("%d %v %s", n, err, statusOf(t, c, id))
	}
	if n, err := c.e.store.ReapPending(context.Background(), -time.Hour); err != nil || n != 0 || statusOf(t, c, id) != "pending" {
		t.Fatalf("a negative ttl: %d %v %s", n, err, statusOf(t, c, id))
	}
}

// The withdrawal has the effects of a member's: queued jobs end, the original object stays (D54), the audit names the reason.
func TestAWithdrawnPendingVersionKeepsItsOriginalAndItsJobEnds(t *testing.T) {
	c := newConv(t)
	c.output("EFF", convtest.Output{Markdown: "# E\nZqxEff text\n"})
	id := c.stub("bob", "eff", "placeholder")
	c.put("bob", id, mediaPDF, "%PDF-1.4 EFF")
	age(t, c, id, 10*24*time.Hour)
	if reap(t, c) != 1 {
		t.Fatal("withdrawn")
	}
	if len(c.mem.Keys()) != 1 {
		t.Fatalf("the original object is kept (D54): %v", c.mem.Keys())
	}
	c.drain()
	if n := ownerCount(t, c, `SELECT count(*) FROM knowledge_conversions WHERE document_id = $1 AND state = 'failed'`, id); n != 1 || !strings.Contains(fmt.Sprint(c.outcomes), "failed") {
		t.Fatalf("the queued job ends as failed (%d): %v", n, c.Outcomes())
	}
	if doc := c.doc("bob", id); doc["status"] != "revoked" {
		t.Fatalf("%v", doc)
	}
}
