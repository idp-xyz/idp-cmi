package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"idp-cmi/internal/kbzip"
)

// Batch 6 (ADR-0001 D96): app.role is only a session variable, so what the policy of a background role allows is what a bug in a
// background job, or an injection in a tenant path, can do. Every attempt is made as the application's own login role, inside tenant
// A's transaction (app.tenant_id = A, as a tenant path has it), with app.role set, against tenant B's rows.

type roles struct {
	*conv
	memB, docB string // tenant B's active memory record and active document (with chunks and projection events)
}

func newRoles(t *testing.T) *roles {
	t.Helper()
	c := newConv(t)
	c.e.must(201, "POST", "/api/v1/sources", "erin", map[string]any{"name": "handbook", "displayName": "Handbook", "kind": "document-store", "trust": "authoritative"})
	r := &roles{conv: c}
	r.memB = r.recordB("b-active", "globex keeps its pickup slots in the morning")
	r.docB = c.e.must(201, "POST", "/api/v1/knowledge/documents", "erin", kbDoc("handbook", "handbook://globex", "", "globex tariff ZqxGlobex applies"))["documentId"].(string)
	return r
}

func (r *roles) recordB(ref, content string) string {
	r.t.Helper()
	r.e.must(201, "POST", "/v1/memory/records", "erin", memory("handbook", ref, "tenant", "", content, "internal", r.e.now))
	var id string
	if err := ownerQuery(r.t, r.e.ownerURL, `SELECT id::text FROM memory_records WHERE prov_ref = $1`, &id, ref); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *roles) owner(sql string, args ...any) {
	r.t.Helper()
	ownerExec(r.t, r.e.ownerURL, sql, args...)
}

// try runs one statement under the role and rolls it back.
func (r *roles) try(role, sql string, args ...any) (int64, error) {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.e.store.Pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true), set_config('app.role', $2, true)`, r.e.tenantA, role); err != nil {
		r.t.Fatal(err)
	}
	tag, err := tx.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

// refused: the statement touches no row, or the database says it is not permitted (42501). Any other error is a fault of the test.
func (r *roles) refused(role, name, sql string, args ...any) {
	r.t.Helper()
	n, err := r.try(role, sql, args...)
	var pe *pgconn.PgError
	switch {
	case err == nil && n > 0:
		r.t.Errorf("%s: the %s role got %d row(s)", name, role, n)
	case err != nil && (!errors.As(err, &pe) || pe.Code != "42501"):
		r.t.Errorf("%s: failed for another reason: %v", name, err)
	}
}

func (r *roles) allowed(role, name string, want int64, sql string, args ...any) {
	r.t.Helper()
	if n, err := r.try(role, sql, args...); err != nil || n != want {
		r.t.Errorf("%s: the %s role: %d row(s), %v (wanted %d)", name, role, n, err, want)
	}
}

// a copy of an existing row under a new key: what an injected INSERT needs to satisfy every constraint of the table
const (
	forgeDocument = `INSERT INTO knowledge_documents SELECT (jsonb_populate_record(d, jsonb_build_object('id', gen_random_uuid(), 'uri', d.uri || 'x'))).* FROM knowledge_documents d WHERE d.id = $1`
	forgeChunk    = `INSERT INTO knowledge_chunks SELECT (jsonb_populate_record(c, '{"seq": 99}')).* FROM knowledge_chunks c WHERE c.document_id = $1 AND c.seq = 0`
	forgeRecord   = `INSERT INTO memory_records SELECT (jsonb_populate_record(m, jsonb_build_object('id', gen_random_uuid()))).* FROM memory_records m WHERE m.id = $1`
)

// Q1
func TestTheEmbedderRoleCannotInsertKnowledge(t *testing.T) {
	r := newRoles(t)
	r.refused("embedder", "a document written", forgeDocument, r.docB)
	r.refused("embedder", "a chunk written", forgeChunk, r.docB)
	r.refused("embedder", "a memory record written", forgeRecord, r.memB)
	r.refused("embedder", "a projection event written", `INSERT INTO projection_events (tenant_id, kind, object_id, version, action) VALUES ($1, 'memory', $2, 1, 'delete')`, r.e.tenantB, r.memB)
	r.refused("embedder", "a tenant policy written", `INSERT INTO tenant_policies (tenant_id, reader_ceiling) VALUES ($1, 'restricted')`, r.e.tenantB)
	r.refused("embedder", "a chunk deleted", `DELETE FROM knowledge_chunks WHERE document_id = $1`, r.docB)
}

// Q2
func TestTheEmbedderRoleCannotChangeContent(t *testing.T) {
	r := newRoles(t)
	r.owner(`INSERT INTO tenant_policies (tenant_id) VALUES ($1) ON CONFLICT (tenant_id) DO NOTHING`, r.e.tenantB)
	for _, tc := range []struct{ name, sql, id string }{
		{"the title of a document", `UPDATE knowledge_documents SET title = 'x' WHERE id = $1`, r.docB},
		{"the visibility of a document", `UPDATE knowledge_documents SET acl_roles = '{x}', sensitivity = 'public' WHERE id = $1`, r.docB},
		{"the status of a document", `UPDATE knowledge_documents SET status = 'revoked' WHERE id = $1`, r.docB},
		{"the text of a chunk", `UPDATE knowledge_chunks SET content = 'x' WHERE document_id = $1`, r.docB},
		{"the indexed text of a chunk", `UPDATE knowledge_chunks SET index_text = 'x' WHERE document_id = $1`, r.docB},
		{"the flags of a chunk", `UPDATE knowledge_chunks SET flags = '{x}' WHERE document_id = $1`, r.docB},
		{"the text of a memory record", `UPDATE memory_records SET content = 'x' WHERE id = $1`, r.memB},
		{"the visibility of a memory record", `UPDATE memory_records SET sensitivity = 'public' WHERE id = $1`, r.memB},
		{"the status of a memory record", `UPDATE memory_records SET status = 'revoked' WHERE id = $1`, r.memB},
		{"the text of a memory record with its vector", `UPDATE memory_records SET embedding = '{1}', embedding_model = 'm', content = 'x' WHERE id = $1`, r.memB},
		{"the text of a chunk with its vector", `UPDATE knowledge_chunks SET embedding = '{1}', embedding_model = 'm', content = 'x' WHERE document_id = $1`, r.docB},
	} {
		r.refused("embedder", tc.name, tc.sql, tc.id)
	}
	r.refused("embedder", "a document moved to another tenant", `UPDATE knowledge_documents SET tenant_id = $2 WHERE id = $1`, r.docB, r.e.tenantA)
	r.refused("embedder", "a chunk moved to another tenant", `UPDATE knowledge_chunks SET tenant_id = $2 WHERE document_id = $1`, r.docB, r.e.tenantA)
	r.refused("embedder", "a memory record moved to another tenant", `UPDATE memory_records SET tenant_id = $2 WHERE id = $1`, r.memB, r.e.tenantA)
	r.refused("embedder", "a tenant's ceiling raised", `UPDATE tenant_policies SET external_model_ceiling = 'restricted' WHERE tenant_id = $1`, r.e.tenantB)
	// what it may do: the six columns
	const six = ` SET embedding = '{1,2}', embedding_model = 'm', embed_error = 'e', embed_error_model = 'm', embed_attempts = 1, embed_retry_at = now()`
	r.allowed("embedder", "the vector of a memory record", 1, `UPDATE memory_records`+six+` WHERE id = $1`, r.memB)
	r.allowed("embedder", "the vector of a chunk", 1, `UPDATE knowledge_chunks`+six+` WHERE document_id = $1 AND seq = 0`, r.docB)
	r.allowed("embedder", "a document is read", 1, `SELECT 1 FROM knowledge_documents WHERE id = $1`, r.docB)
	r.allowed("embedder", "a tenant policy is read", 1, `SELECT 1 FROM tenant_policies WHERE tenant_id = $1`, r.e.tenantB)
	// values stored out of line (long incompressible text, a long vector) are not mistaken for changed ones
	const long = `(SELECT string_agg(md5(g::text), '') FROM generate_series(1, 2000) g)`
	r.owner(`UPDATE memory_records SET content = `+long+`, embedding = array_fill(0.5::real, ARRAY[4000]) WHERE id = $1`, r.memB)
	r.owner(`UPDATE knowledge_chunks SET content = `+long+`, embedding = array_fill(0.5::real, ARRAY[4000]) WHERE document_id = $1`, r.docB)
	r.allowed("embedder", "a failure beside large values of a memory record", 1, `UPDATE memory_records SET embed_attempts = 2 WHERE id = $1`, r.memB)
	r.allowed("embedder", "a new vector beside large values of a chunk", 1, `UPDATE knowledge_chunks SET embedding = array_fill(0.25::real, ARRAY[4000]) WHERE document_id = $1 AND seq = 0`, r.docB)
	r.refused("embedder", "large text of a chunk changed at its end", `UPDATE knowledge_chunks SET content = content || 'x' WHERE document_id = $1`, r.docB)
	// a column added later is refused without a change to the guard
	for _, table := range []string{"memory_records", "knowledge_chunks"} {
		r.owner(`ALTER TABLE ` + table + ` ADD COLUMN added_later text`)
	}
	r.refused("embedder", "a new column of a memory record", `UPDATE memory_records SET added_later = 'x' WHERE id = $1`, r.memB)
	r.refused("embedder", "a new column of a chunk", `UPDATE knowledge_chunks SET added_later = 'x' WHERE document_id = $1`, r.docB)
	r.allowed("embedder", "the vector still, with a new column", 1, `UPDATE memory_records SET embed_attempts = 3 WHERE id = $1`, r.memB)
	// with pgvector the copy follows the array through its own trigger and cannot be written by itself
	var copies int
	if err := ownerQuery(t, r.e.ownerURL, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'memory_records' AND column_name = 'embedding_v'`, &copies); err != nil {
		t.Fatal(err)
	}
	if copies == 1 {
		r.refused("embedder", "the vector copy of a memory record", `UPDATE memory_records SET embedding_v = '[9,9]' WHERE id = $1`, r.memB)
		r.refused("embedder", "the vector copy of a chunk", `UPDATE knowledge_chunks SET embedding_v = '[9,9]' WHERE document_id = $1`, r.docB)
	}
}

// Q3
func TestTheEmbedderRoleCannotGiveAVectorToARecordThatIsGone(t *testing.T) {
	r := newRoles(t)
	revoked := r.recordB("b-revoked", "globex revoked")
	expired := r.recordB("b-expired", "globex expired")
	erasing := r.recordB("b-erasing", "globex erasing")
	r.owner(`UPDATE memory_records SET status = 'revoked' WHERE id = $1`, revoked)
	r.owner(`UPDATE memory_records SET status = 'expired' WHERE id = $1`, expired)
	r.owner(`UPDATE memory_records SET erasure_id = gen_random_uuid() WHERE id = $1`, erasing)
	const write = `UPDATE memory_records SET embedding = '{1,2}', embedding_model = 'm' WHERE id = $1`
	r.refused("embedder", "a revoked record", write, revoked)
	r.refused("embedder", "an expired record", write, expired)
	r.refused("embedder", "a record under erasure", write, erasing)
	r.allowed("embedder", "an active record", 1, write, r.memB)
	r.allowed("embedder", "the vector of a revoked record is cleared", 1, `UPDATE memory_records SET embedding = NULL WHERE id = $1`, revoked)
}

// Q4
func TestTheEmbedderRoleCannotRewriteAProjectionEvent(t *testing.T) {
	r := newRoles(t)
	var ev int64
	if err := ownerQuery(t, r.e.ownerURL, `SELECT id FROM projection_events WHERE object_id = $1`, &ev, r.memB); err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string]string{
		"another object":  `object_id = gen_random_uuid()`,
		"another kind":    `kind = 'chunk'`,
		"another seq":     `seq = 7`,
		"another version": `version = 99`,
		"another action":  `action = 'delete'`,
		"another age":     `created_at = now() + interval '1 day'`,
		"a reason":        `processed_reason = 'erased', processed_at = now()`,
	} {
		r.refused("embedder", name, `UPDATE projection_events SET `+set+` WHERE id = $1`, ev)
	}
	r.refused("embedder", "another tenant", `UPDATE projection_events SET tenant_id = $2 WHERE id = $1`, ev, r.e.tenantA)
	r.allowed("embedder", "a claim", 1, `UPDATE projection_events SET claimed_until = now(), claim_token = 't' WHERE id = $1`, ev)
	r.allowed("embedder", "done", 1, `UPDATE projection_events SET processed_at = now(), attempts = attempts + 1 WHERE id = $1`, ev)
}

// Q5
func TestTheSweeperRoleTouchesOnlyRecordsThatAreDue(t *testing.T) {
	r := newRoles(t)
	later := r.recordB("b-later", "globex later")
	due := r.recordB("b-due", "globex due")
	r.owner(`UPDATE memory_records SET valid_until = now() + interval '1 day' WHERE id = $1`, later)
	r.owner(`UPDATE memory_records SET valid_until = now() - interval '1 minute' WHERE id = $1`, due)
	for name, id := range map[string]string{"without an end": r.memB, "not yet due": later} {
		r.refused("sweeper", name+" is read", `SELECT content FROM memory_records WHERE id = $1`, id)
		r.refused("sweeper", name+" is expired", `UPDATE memory_records SET status = 'expired', version = version + 1 WHERE id = $1`, id)
		r.refused("sweeper", name+" is expired by ending it now", `UPDATE memory_records SET status = 'expired', version = version + 1, valid_until = now() WHERE id = $1`, id)
	}
	for name, set := range map[string]string{
		"rewritten":                    `content = 'x'`,
		"rewritten while expiring":     `status = 'expired', version = version + 1, content = 'x'`,
		"revoked":                      `status = 'revoked', version = version + 1`,
		"expired without a version":    `status = 'expired'`,
		"expired with two versions":    `status = 'expired', version = version + 2`,
		"a version without expiring":   `version = version + 1`,
		"its end moved":                `status = 'expired', version = version + 1, valid_until = now() - interval '1 year'`,
		"shown to all while expiring":  `status = 'expired', version = version + 1, acl_roles = '{}', sensitivity = 'public'`,
		"given a vector with expiring": `status = 'expired', version = version + 1, embedding = '{1}'`,
	} {
		r.refused("sweeper", "a due record "+name, `UPDATE memory_records SET `+set+` WHERE id = $1`, due)
	}
	r.refused("sweeper", "moved to another tenant", `UPDATE memory_records SET tenant_id = $2, status = 'expired', version = version + 1 WHERE id = $1`, due, r.e.tenantA)
	r.refused("sweeper", "a record written", forgeRecord, due)
	r.allowed("sweeper", "a due record expires", 1, `UPDATE memory_records SET status = 'expired', version = version + 1 WHERE id = $1 AND status = 'active'`, due)
	r.owner(`UPDATE memory_records SET status = 'expired' WHERE id = $1`, due)
	r.refused("sweeper", "an expired record revived", `UPDATE memory_records SET status = 'active', version = version + 1 WHERE id = $1`, due)
}

// Q6
func TestTheSweeperRoleSeesOnlyIdempotencyKeysPastTheirWindow(t *testing.T) {
	r := newRoles(t)
	const seed = `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response, created_at) VALUES ($1, 'erin', $2, 'h', 201, '{"secret":1}', now() - $3::interval)`
	r.owner(seed, r.e.tenantB, "fresh", "23 hours")
	r.owner(seed, r.e.tenantB, "old", "25 hours")
	r.refused("sweeper", "a fresh key is read", `SELECT response FROM idempotency_keys WHERE key = 'fresh'`)
	r.refused("sweeper", "a fresh key is deleted", `DELETE FROM idempotency_keys WHERE key = 'fresh'`)
	r.refused("sweeper", "a fresh key is deleted blindly", `DELETE FROM idempotency_keys WHERE tenant_id <> current_tenant() AND key = 'fresh'`)
	r.refused("sweeper", "a key is written", `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response) VALUES ($1, 'erin', 'new', 'h', 201, '{}')`, r.e.tenantB)
	r.allowed("sweeper", "an old key is deleted", 1, `DELETE FROM idempotency_keys WHERE key = 'old'`)
}

// Q7
func TestTheConverterRoleCannotRewriteAConversion(t *testing.T) {
	r := newRoles(t)
	job := func(state string) string {
		var id string
		if err := ownerQuery(t, r.e.ownerURL, `INSERT INTO knowledge_conversions (id, tenant_id, document_id, document_version, original_key, original_sha256, media_type, byte_size, requested_by, state, result_key)
			SELECT gen_random_uuid(), tenant_id, id, version, 'k', 's', 'application/pdf', 1, 'erin', $2, 'staged' FROM knowledge_documents WHERE id = $1 RETURNING id::text`, &id, r.docB, state); err != nil {
			t.Fatal(err)
		}
		return id
	}
	succeeded, failed, running, queued := job("succeeded"), job("failed"), job("running"), job("queued")
	r.owner(`UPDATE knowledge_conversions SET lease_until = now() - interval '1 minute' WHERE id = $1`, running)
	for name, id := range map[string]string{"a succeeded job": succeeded, "a failed job": failed} {
		r.refused("converter", name+": another result", `UPDATE knowledge_conversions SET result_key = 'other' WHERE id = $1`, id)
		r.refused("converter", name+": run again", `UPDATE knowledge_conversions SET state = 'running', result_key = NULL WHERE id = $1`, id)
	}
	for name, set := range map[string]string{
		"another result":        `result_key = 'other'`,
		"another result digest": `result_sha256 = 'other'`,
		"another result size":   `result_bytes = 5`,
		"succeeded":             `state = 'succeeded'`,
		"queued":                `state = 'queued'`,
		"another original":      `original_key = 'other'`,
		"another original sum":  `original_sha256 = 'other'`,
		"another requester":     `requested_by = 'x'`,
		"another workspace":     `workspace_id = 'x'`,
		"claimed with a result": `state = 'running', lease_owner = 'w', result_key = 'other'`,
		"failed with a result":  `state = 'failed', result_key = 'other'`,
	} {
		r.refused("converter", "a running job: "+name, `UPDATE knowledge_conversions SET `+set+` WHERE id = $1`, running)
	}
	other := r.e.must(201, "POST", "/api/v1/knowledge/documents", "erin", kbDoc("handbook", "handbook://other", "", "another text"))["documentId"].(string)
	r.refused("converter", "a running job given another document", `UPDATE knowledge_conversions SET document_id = $2 WHERE id = $1`, running, other)
	r.refused("converter", "a queued job failed", `UPDATE knowledge_conversions SET state = 'failed' WHERE id = $1`, queued)
	r.refused("converter", "a job moved to another tenant", `UPDATE knowledge_conversions SET tenant_id = $2 WHERE id = $1`, running, r.e.tenantA)
	r.refused("converter", "a job written", `INSERT INTO knowledge_conversions (id, tenant_id, document_id, document_version, original_key, original_sha256, media_type, byte_size, requested_by)
		SELECT gen_random_uuid(), tenant_id, document_id, document_version, original_key, original_sha256, media_type, byte_size, requested_by FROM knowledge_conversions WHERE id = $1`, queued)
	r.refused("converter", "a job deleted", `DELETE FROM knowledge_conversions WHERE id = $1`, queued)
	const claim = `UPDATE knowledge_conversions SET state = 'running', lease_owner = 'w', lease_until = now(), attempts = attempts + 1, started_at = now(), updated_at = now(), result_key = NULL, result_sha256 = NULL, result_bytes = NULL WHERE id = $1`
	r.allowed("converter", "a claim", 1, claim, queued)
	r.allowed("converter", "a claim taken over", 1, claim, running)
	r.allowed("converter", "a dead job", 1, `UPDATE knowledge_conversions SET state = 'failed', error_code = 'c', error_detail = 'd', finished_at = now(), updated_at = now(), lease_owner = NULL, result_key = NULL WHERE id = $1`, running)
}

// Q7, the live job: the converter's work is the due and the dead, not the job a worker of another tenant holds.
func TestTheConverterRoleCannotFailAJobThatIsStillLeased(t *testing.T) {
	r := newRoles(t)
	job := func(state, lease, next string) string {
		var id string
		if err := ownerQuery(t, r.e.ownerURL, `INSERT INTO knowledge_conversions (id, tenant_id, document_id, document_version, original_key, original_sha256, media_type, byte_size, requested_by, state, lease_until, next_attempt_at)
			SELECT gen_random_uuid(), tenant_id, id, version, 'k', 's', 'application/pdf', 1, 'erin', $2, now() + $3::interval, now() + $4::interval FROM knowledge_documents WHERE id = $1 RETURNING id::text`, &id, r.docB, state, lease, next); err != nil {
			t.Fatal(err)
		}
		return id
	}
	live, lapsed := job("running", "10 minutes", "0"), job("running", "-1 minute", "0")
	unleased := job("running", "0", "0")
	r.owner(`UPDATE knowledge_conversions SET lease_until = NULL WHERE id = $1`, unleased)
	waiting, due := job("queued", "0", "10 minutes"), job("queued", "0", "-1 minute")
	const claim = `UPDATE knowledge_conversions SET state = 'running', lease_owner = 'w', lease_until = now() + interval '1 hour', attempts = attempts + 1 WHERE id = $1`
	const give = `UPDATE knowledge_conversions SET state = 'failed', lease_owner = NULL, finished_at = now() WHERE id = $1`
	for name, id := range map[string]string{"a leased job": live, "a running job without a lease": unleased} {
		r.refused("converter", name+" is failed", give, id)
		r.refused("converter", name+" is taken over", claim, id)
		r.refused("converter", name+" is failed by ending its lease in the same statement", `UPDATE knowledge_conversions SET state = 'failed', lease_until = now() - interval '1 hour' WHERE id = $1`, id)
	}
	r.refused("converter", "a job that waits for its retry time is claimed", claim, waiting)
	r.allowed("converter", "a lapsed job is taken over", 1, claim, lapsed)
	r.allowed("converter", "a lapsed job is failed", 1, give, lapsed)
	r.allowed("converter", "a due job is claimed", 1, claim, due)
}

// Q8
func TestTheConverterRoleDeletesOnlyExpiredTicketUses(t *testing.T) {
	r := newRoles(t)
	const seed = `INSERT INTO knowledge_ticket_uses (jti, tenant_id, document_id, job_id, kind, expires_at) SELECT $1, tenant_id, id, gen_random_uuid(), 'read', now() + $3::interval FROM knowledge_documents WHERE id = $2`
	r.owner(seed, "live", r.docB, "5 minutes")
	r.owner(seed, "gone", r.docB, "-2 hours")
	r.refused("converter", "a live use is read", `SELECT 1 FROM knowledge_ticket_uses WHERE jti = 'live'`)
	r.refused("converter", "a live use is deleted", `DELETE FROM knowledge_ticket_uses WHERE jti = 'live'`)
	r.refused("converter", "a use is written", `INSERT INTO knowledge_ticket_uses (jti, tenant_id, document_id, job_id, kind, expires_at) VALUES ('new', $1, $2, gen_random_uuid(), 'read', now())`, r.e.tenantB, r.docB)
	r.refused("converter", "a use is changed", `UPDATE knowledge_ticket_uses SET expires_at = now() - interval '1 day' WHERE jti = 'gone'`)
	r.allowed("converter", "an expired use is deleted", 1, `DELETE FROM knowledge_ticket_uses WHERE jti = 'gone'`)
}

// Q9
func TestTheImporterRoleCannotRewriteAnImport(t *testing.T) {
	r := newRoles(t)
	imp := func(state string) string {
		var id string
		if err := ownerQuery(t, r.e.ownerURL, `INSERT INTO knowledge_imports (id, tenant_id, knowledge_base, requested_by, state, zip_key, zip_bytes) VALUES (gen_random_uuid(), $1, 'me', 'erin', $2, 'zip', 1) RETURNING id::text`, &id, r.e.tenantB, state); err != nil {
			t.Fatal(err)
		}
		return id
	}
	uploading, queued, running, done := imp("uploading"), imp("queued"), imp("running"), imp("done")
	r.owner(`UPDATE knowledge_imports SET lease_until = now() - interval '1 minute' WHERE id = $1`, running)
	r.owner(`UPDATE knowledge_imports SET created_at = now() - interval '2 hours' WHERE id = $1`, uploading)
	r.owner(`INSERT INTO knowledge_import_entries (import_id, tenant_id, seq, path, uri) VALUES ($1, $2, 0, 'a.md', 'kb://me/a.md')`, running, r.e.tenantB)
	const claim = `state = 'running', lease_owner = 'w', lease_until = now(), attempts = attempts + 1, updated_at = now(), claimed_at = now(), started_at = now()`
	for name, id := range map[string]string{"uploading": uploading, "queued": queued, "running": running, "done": done} {
		r.refused("importer", name+": another archive", `UPDATE knowledge_imports SET zip_key = 'other' WHERE id = $1`, id)
		r.refused("importer", name+": another archive with a claim", `UPDATE knowledge_imports SET zip_key = 'other', `+claim+` WHERE id = $1`, id)
		r.refused("importer", name+": another tenant", `UPDATE knowledge_imports SET tenant_id = $2, `+claim+` WHERE id = $1`, id, r.e.tenantA)
		r.refused("importer", name+": another requester", `UPDATE knowledge_imports SET requested_by = 'x', `+claim+` WHERE id = $1`, id)
		r.refused("importer", name+": other rights", `UPDATE knowledge_imports SET visibility = '{"roles":["cmi-admin"]}', `+claim+` WHERE id = $1`, id)
	}
	r.refused("importer", "a done import run again", `UPDATE knowledge_imports SET state = 'running' WHERE id = $1`, done)
	r.refused("importer", "a done import failed", `UPDATE knowledge_imports SET state = 'failed' WHERE id = $1`, done)
	r.refused("importer", "a queued import done", `UPDATE knowledge_imports SET state = 'done' WHERE id = $1`, queued)
	r.refused("importer", "a queued import failed", `UPDATE knowledge_imports SET state = 'failed' WHERE id = $1`, queued)
	r.refused("importer", "an upload claimed", `UPDATE knowledge_imports SET state = 'running' WHERE id = $1`, uploading)
	r.refused("importer", "an import written", `INSERT INTO knowledge_imports (id, tenant_id, knowledge_base, requested_by, state, zip_key, zip_bytes) VALUES (gen_random_uuid(), $1, 'me', 'erin', 'queued', 'zip', 1)`, r.e.tenantB)
	r.refused("importer", "an import deleted", `DELETE FROM knowledge_imports WHERE id = $1`, queued)
	r.refused("importer", "an entry read", `SELECT path FROM knowledge_import_entries WHERE import_id = $1`, running)
	r.refused("importer", "an entry changed", `UPDATE knowledge_import_entries SET path = 'b.md' WHERE import_id = $1`, running)
	r.refused("importer", "an entry written", `INSERT INTO knowledge_import_entries (import_id, tenant_id, seq, path, uri) VALUES ($1, $2, 1, 'b.md', 'kb://me/b.md')`, running, r.e.tenantB)
	r.refused("importer", "an entry deleted", `DELETE FROM knowledge_import_entries WHERE import_id = $1`, running)
	r.allowed("importer", "a claim", 1, `UPDATE knowledge_imports SET `+claim+` WHERE id = $1`, queued)
	r.allowed("importer", "a claim taken over", 1, `UPDATE knowledge_imports SET `+claim+` WHERE id = $1`, running)
	const give = `UPDATE knowledge_imports SET state = 'failed', error = 'e', lease_owner = NULL, lease_until = NULL, finished_at = now(), updated_at = now() WHERE id = $1`
	r.allowed("importer", "a dead job", 1, give, running)
	r.allowed("importer", "an upload that never ended", 1, give, uploading)
}

// Q9, the live job and the upload in progress.
func TestTheImporterRoleCannotFailAnImportThatIsStillLeasedOrStillUploading(t *testing.T) {
	r := newRoles(t)
	imp := func(state, lease, age string) string {
		var id string
		if err := ownerQuery(t, r.e.ownerURL, `INSERT INTO knowledge_imports (id, tenant_id, knowledge_base, requested_by, state, zip_key, zip_bytes, lease_until, created_at)
			VALUES (gen_random_uuid(), $1, 'me', 'erin', $2, 'zip', 1, now() + $3::interval, now() - $4::interval) RETURNING id::text`, &id, r.e.tenantB, state, lease, age); err != nil {
			t.Fatal(err)
		}
		return id
	}
	live, lapsed := imp("running", "10 minutes", "3 hours"), imp("running", "-1 minute", "0")
	unleased := imp("running", "0", "3 hours")
	r.owner(`UPDATE knowledge_imports SET lease_until = NULL WHERE id = $1`, unleased)
	uploading, abandoned := imp("uploading", "0", "59 minutes"), imp("uploading", "0", "61 minutes")
	const claim = `UPDATE knowledge_imports SET state = 'running', lease_owner = 'w', lease_until = now() + interval '1 hour', attempts = attempts + 1 WHERE id = $1`
	const give = `UPDATE knowledge_imports SET state = 'failed', lease_owner = NULL, finished_at = now() WHERE id = $1`
	for name, id := range map[string]string{"a leased import": live, "a running import without a lease": unleased} {
		r.refused("importer", name+" is failed", give, id)
		r.refused("importer", name+" is taken over", claim, id)
		r.refused("importer", name+" is failed by ending its lease in the same statement", `UPDATE knowledge_imports SET state = 'failed', lease_until = now() - interval '1 hour' WHERE id = $1`, id)
	}
	r.refused("importer", "an upload in progress is failed", give, uploading)
	r.allowed("importer", "a lapsed import is taken over", 1, claim, lapsed)
	r.allowed("importer", "a lapsed import is failed", 1, give, lapsed)
	r.allowed("importer", "an upload that never ended is failed", 1, give, abandoned)
}

// Q10: after the narrowing every background path still changes its rows. The real store functions, not copies of their statements.
func TestTheBackgroundRolesStillDoTheirWork(t *testing.T) {
	ctx := context.Background()

	for _, pass := range []string{"projection", "backfill"} {
		for _, kind := range []string{"memory", "chunks"} {
			for status, permanent := range map[int]bool{400: true, 500: false} {
				t.Run("embed/"+pass+"/"+kind+"/"+map[bool]string{true: "permanent", false: "transient"}[permanent], func(t *testing.T) {
					e := newEnv(t)
					retireSetup(e)
					e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": "orders", "displayName": "Orders", "kind": "domain-system", "trust": "authoritative"})
					inner := e.embedder
					seedMatrix(t, e, kind, 4, 1)
					m := newMatrixEmbedder(inner)
					m.badStatus = status
					e.store.Embedder = m
					if err := runPass(e, pass); err != nil {
						t.Fatal(err)
					}
					conn := retireOwner(e, t)
					vectors, total, recorded := matrixCounts(t, conn)
					perm, attempts, retry, vector := badState(t, conn)
					if vectors != total-1 || recorded != 1 || perm != permanent || (!permanent && attempts != 1) || retry == permanent || vector {
						t.Fatalf("vectors %d of %d, recorded %d; the refused text: permanent %v attempts %d retry %v vector %v", vectors, total, recorded, perm, attempts, retry, vector)
					}
					if pass == "projection" {
						if open := count(t, conn, `SELECT count(*) FROM projection_events WHERE processed_at IS NULL`); open != 0 {
							t.Fatalf("%d events left open", open)
						}
					}
				})
			}
		}
	}

	t.Run("projection-claim-release-done-and-clearing", func(t *testing.T) {
		e := newEnv(t)
		retireSetup(e)
		conn := retireOwner(e, t)
		e.store.Embedder = nil // written without vectors: the projection has them to make (D102)
		rec := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r1", "tenant", "", "a record to forget", "internal", e.now))["recordId"].(string)
		doc := e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://w", "", longText("work", 3)))["documentId"].(string)
		inner := e.embedder
		down := newMatrixEmbedder(inner)
		down.allStatus = 503
		e.store.Embedder = down
		if _, err := e.store.Project(ctx, 200); err == nil {
			t.Fatal("the endpoint is down")
		}
		open := count(t, conn, `SELECT count(*) FROM projection_events WHERE processed_at IS NULL`)
		if released := count(t, conn, `SELECT count(*) FROM projection_events WHERE processed_at IS NULL AND claimed_until IS NULL AND claim_token IS NULL AND attempts = 1`); open == 0 || released != open {
			t.Fatalf("the claim is given back: %d of %d", released, open)
		}
		e.store.Embedder = inner
		if n, err := e.store.Project(ctx, 200); err != nil || n != open {
			t.Fatalf("done: %d of %d, %v", n, open, err)
		}
		if n := count(t, conn, `SELECT count(*) FROM projection_events WHERE processed_at IS NOT NULL AND claim_token IS NOT NULL`); n != open {
			t.Fatalf("claimed and done: %d of %d", n, open)
		}
		const held = `SELECT (SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL) + (SELECT count(*) FROM knowledge_chunks WHERE embedding IS NOT NULL)`
		if count(t, conn, held) < 2 {
			t.Fatal("vectors were written")
		}
		// no longer active, the vector still there: the delete event clears it
		if _, err := conn.Exec(ctx, `UPDATE memory_records SET status = 'revoked' WHERE id = $1`, rec); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `UPDATE knowledge_documents SET status = 'revoked' WHERE id = $1`, doc); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `INSERT INTO projection_events (tenant_id, kind, object_id, seq, version, action)
			SELECT tenant_id, 'memory', id, 0, version, 'delete' FROM memory_records WHERE id = $1
			UNION ALL SELECT tenant_id, 'chunk', document_id, seq, 1, 'delete' FROM knowledge_chunks WHERE document_id = $2`, rec, doc); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Project(ctx, 200); err != nil {
			t.Fatal(err)
		}
		if n := count(t, conn, held); n != 0 {
			t.Fatalf("%d vectors of rows that are gone remain", n)
		}
		if _, _, err := e.store.ProjectionTotals(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("conversions-and-tickets", func(t *testing.T) {
		c := newConv(t)
		id := c.stub("bob", "w", "placeholder")
		c.put("bob", id, mediaPDF, "%PDF-1.4 W")
		conn := retireOwner(c.e, t)
		claim := func(want int) {
			t.Helper()
			jobs, err := c.e.store.ClaimConversions(ctx, "w", 5)
			if err != nil || len(jobs) != want {
				t.Fatalf("claimed %d, wanted %d: %v", len(jobs), want, err)
			}
		}
		claim(1)
		if _, err := conn.Exec(ctx, `UPDATE knowledge_conversions SET lease_until = now() - interval '1 minute', result_key = 'staged'`); err != nil {
			t.Fatal(err)
		}
		claim(1) // a lapsed lease is taken over
		if n := count(t, conn, `SELECT count(*) FROM knowledge_conversions WHERE state = 'running' AND attempts = 2 AND result_key IS NULL`); n != 1 {
			t.Fatal("taken over")
		}
		if _, err := conn.Exec(ctx, `UPDATE knowledge_conversions SET lease_until = now() - interval '1 minute', attempts = 4, result_key = 'staged'`); err != nil {
			t.Fatal(err)
		}
		claim(0)
		if n := count(t, conn, `SELECT count(*) FROM knowledge_conversions WHERE state = 'failed' AND error_code = 'attempts_exhausted' AND result_key IS NULL AND finished_at IS NOT NULL`); n != 1 {
			t.Fatal("the dead job is failed")
		}
		if _, err := conn.Exec(ctx, `INSERT INTO knowledge_ticket_uses (jti, tenant_id, document_id, job_id, kind, expires_at)
			SELECT j, tenant_id, id, gen_random_uuid(), 'read', now() - a::interval FROM knowledge_documents, (VALUES ('old', '2 hours'), ('recent', '10 minutes')) v(j, a) WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if n, err := c.e.store.PurgeTicketUses(ctx); err != nil || n != 1 {
			t.Fatalf("purged %d %v", n, err)
		}
	})

	t.Run("imports", func(t *testing.T) {
		c := newConv(t)
		conn := retireOwner(c.e, t)
		start := func(name string) string {
			t.Helper()
			st, id, out := startImport(c.e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: name, data: md("# X\n" + name + " text\n")}))
			if id == "" {
				t.Fatalf("%d %v", st, out)
			}
			return id
		}
		state := func(id string) (s string) {
			t.Helper()
			if err := conn.QueryRow(ctx, `SELECT state FROM knowledge_imports WHERE id = $1`, id).Scan(&s); err != nil {
				t.Fatal(err)
			}
			return s
		}
		set := func(sql, id string) {
			t.Helper()
			if _, err := conn.Exec(ctx, sql, id); err != nil {
				t.Fatal(err)
			}
		}
		im := newImporter(c.e, kbzip.Limits{}, nil)
		queued := start("q.md")
		if n := im.tick(t); n != 1 || state(queued) != "done" {
			t.Fatalf("a queued job is claimed and run: %d %s", n, state(queued))
		}
		lapsed := start("l.md")
		set(`UPDATE knowledge_imports SET state = 'running', attempts = 1, lease_owner = 'dead', lease_until = now() - interval '1 minute' WHERE id = $1`, lapsed)
		if n := im.tick(t); n != 1 || state(lapsed) != "done" {
			t.Fatalf("a lapsed lease is taken over: %d %s", n, state(lapsed))
		}
		dead := start("d.md")
		set(`UPDATE knowledge_imports SET state = 'running', attempts = 100, lease_owner = 'dead', lease_until = now() - interval '1 minute' WHERE id = $1`, dead)
		if n := im.tick(t); n != 1 || state(dead) != "failed" {
			t.Fatalf("a dead job is failed: %d %s", n, state(dead))
		}
		upload := start("u.md")
		set(`UPDATE knowledge_imports SET state = 'uploading', created_at = now() - interval '2 hours' WHERE id = $1`, upload)
		if _, err := c.e.store.SweepImports(ctx); err != nil || state(upload) != "failed" {
			t.Fatalf("an upload that never ended is failed: %v %s", err, state(upload))
		}
	})

	t.Run("sweep", func(t *testing.T) {
		r := newRoles(t)
		r.owner(`UPDATE memory_records SET valid_until = now() - interval '1 minute' WHERE id = $1`, r.memB)
		const seed = `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response, created_at) VALUES ($1, 'erin', $2, 'h', 201, '{}', now() - $3::interval)`
		r.owner(seed, r.e.tenantB, "fresh", "23 hours")
		r.owner(seed, r.e.tenantB, "old", "25 hours")
		if n, err := r.e.store.Sweep(ctx); err != nil || n != 1 {
			t.Fatalf("swept %d %v", n, err)
		}
		conn := retireOwner(r.e, t)
		if n := count(t, conn, `SELECT count(*) FROM memory_records WHERE status = 'expired' AND version = 2`); n != 1 {
			t.Fatal("the due record expired")
		}
		if count(t, conn, `SELECT count(*) FROM idempotency_keys WHERE key = 'old'`) != 0 || count(t, conn, `SELECT count(*) FROM idempotency_keys WHERE key = 'fresh'`) != 1 {
			t.Fatal("only the old key is purged")
		}
	})
}
