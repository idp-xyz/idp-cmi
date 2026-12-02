-- idp-cmi schema v23 (ADR-0001 D82, H6): the unified erasure API. An erasure is requested by one eraser and approved by another
-- (status awaiting_approval, then pending); a subject is kept as an HMAC under the tenant's key, so the record of the processing
-- names no one; the same subject is asked for once (a unique index), whatever the number of requests.

-- the key an erasure HMACs a subject with: one per tenant, made on first use
CREATE TABLE tenant_keys (
  tenant_id uuid PRIMARY KEY REFERENCES tenants(id),
  key       bytea NOT NULL CHECK (length(key) >= 32)
);
ALTER TABLE tenant_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenant_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON tenant_keys USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());
GRANT SELECT, INSERT ON tenant_keys TO idp_cmi_app;

ALTER TABLE erasures DROP CONSTRAINT erasures_status_check;
ALTER TABLE erasures ADD CONSTRAINT erasures_status_check CHECK (status IN ('awaiting_approval', 'pending', 'running', 'verified', 'failed'));
ALTER TABLE erasures
  ADD COLUMN subject_hmac   text,         -- HMAC-SHA256 under the tenant key of the subject of a subject erasure (kept for good)
  ADD COLUMN subject_plain  text,         -- the subject itself, only until the erasure is verified: the purge selects by it
  ADD COLUMN approved_by    text,
  ADD COLUMN approved_at    timestamptz,
  ADD COLUMN reason_sha256  text,         -- the reason is kept as its digest: it may name people
  ADD COLUMN idem_key       text,         -- the requester's Idempotency-Key
  ADD COLUMN request_hmac   text,  ADD COLUMN lease_until    timestamptz,   -- the worker that is purging it owns it until then (renewed between the domains)
  ADD COLUMN lease_token    uuid;          -- who owns it: every write of the purge is made under it
         -- HMAC of the request under the tenant key: the same key with another request is a conflict
-- a failed erasure does not hold the subject: the next request for them is a new erasure
CREATE UNIQUE INDEX erasures_one_per_subject ON erasures (tenant_id, subject_hmac) WHERE subject_hmac IS NOT NULL AND status <> 'failed';
CREATE UNIQUE INDEX erasures_one_per_key ON erasures (tenant_id, requested_by, idem_key) WHERE idem_key IS NOT NULL;
CREATE INDEX erasures_subject_open ON erasures (tenant_id, subject_hmac) WHERE subject_hmac IS NOT NULL AND status IN ('pending', 'running');

-- erasures made before. As in 0013, row-level security is off for these statements, so a schema owner that is not a superuser sees the rows.
ALTER TABLE erasures NO FORCE ROW LEVEL SECURITY;
ALTER TABLE tenant_keys NO FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_events NO FORCE ROW LEVEL SECURITY;

-- failed is for good (the attempts are used up); an erasure that failed and may still be retried is pending, as the worker now keeps it
UPDATE erasures SET status = 'pending' WHERE status = 'failed' AND attempts < 5;

-- HMAC-SHA256 as the Go code computes it (key shorter than the block, message = label, a zero byte, value), built from sha256(bytea) of
-- PostgreSQL 11 and later, so that no extension is needed
CREATE FUNCTION pg_temp.hmac_hex(k bytea, label text, val text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE kp bytea := k || decode(repeat('00', 64 - length(k)), 'hex'); ip bytea := kp; op bytea := kp; i int;
BEGIN
  FOR i IN 0..63 LOOP
    ip := set_byte(ip, i, get_byte(kp, i) # 54);
    op := set_byte(op, i, get_byte(kp, i) # 92);
  END LOOP;
  RETURN encode(sha256(op || sha256(ip || convert_to(label, 'UTF8') || '\x00'::bytea || convert_to(val, 'UTF8'))), 'hex');
END $$;

-- a tenant that has a subject erasure from before gets its key now: the subject of one that is not finished is given its HMAC, so the barrier
-- and the uniqueness hold for it (one per subject: the latest of those that did not fail; the others keep no HMAC)
INSERT INTO tenant_keys (tenant_id, key)
  SELECT DISTINCT tenant_id, decode(replace(gen_random_uuid()::text || gen_random_uuid()::text, '-', ''), 'hex') FROM erasures WHERE selector ? 'subject'
  ON CONFLICT DO NOTHING;
UPDATE erasures e SET subject_hmac = pg_temp.hmac_hex(k.key, 'subject', e.selector ->> 'subject')
  FROM tenant_keys k, (
    SELECT DISTINCT ON (tenant_id, selector ->> 'subject') id FROM erasures
    WHERE selector ? 'subject' AND status <> 'failed' ORDER BY tenant_id, selector ->> 'subject', created_at DESC) latest
  WHERE k.tenant_id = e.tenant_id AND latest.id = e.id;

-- one that failed for good (the attempts are used up: the worker no longer retries it) is given its HMAC as well, whatever else holds the
-- subject (a failed erasure is outside the unique index), and below keeps no subject in the clear: a later erasure of the subject takes
-- its targets over
UPDATE erasures e SET subject_hmac = pg_temp.hmac_hex(k.key, 'subject', e.selector ->> 'subject')
  FROM tenant_keys k WHERE k.tenant_id = e.tenant_id AND e.selector ? 'subject' AND e.status = 'failed' AND e.attempts >= 5;

-- the reason becomes its digest (also inside the selector), the subject leaves the selector (an unfinished one keeps it as subject_plain
-- until it is verified)
UPDATE erasures SET reason_sha256 = encode(sha256(convert_to(reason, 'UTF8')), 'hex'), reason = '',
  subject_plain = CASE WHEN status <> 'verified' AND NOT (status = 'failed' AND attempts >= 5) THEN selector ->> 'subject' END,
  selector = selector - 'subject' - 'reason', approved_by = requested_by, approved_at = created_at;

-- the reasons the audit kept: of an erasure request (a digest instead) and of a member's delete of their memory (gone)
UPDATE audit_events SET detail = (detail - 'reason') || jsonb_build_object('reasonSha256', encode(sha256(convert_to(detail ->> 'reason', 'UTF8')), 'hex'))
  WHERE action = 'erasure.request' AND detail -> 'reason' IS NOT NULL;
-- and the purpose of a denial by the policy point, which was the reason of the erasure request
UPDATE audit_events SET detail = jsonb_set(detail, '{purpose}', '"erasure"') WHERE action = 'pdp.deny' AND detail ->> 'action' = 'erasure.request' AND detail -> 'purpose' IS NOT NULL;
UPDATE audit_events SET detail = detail - 'reason' WHERE action = 'memory.revoke_own' AND detail -> 'reason' IS NOT NULL;

ALTER TABLE audit_events FORCE ROW LEVEL SECURITY;
ALTER TABLE tenant_keys FORCE ROW LEVEL SECURITY;
ALTER TABLE erasures FORCE ROW LEVEL SECURITY;

-- what a subject erasure takes the subject's name out of in rows that stay (column grants: the service may not rewrite anything else)
GRANT UPDATE (created_by) ON sources, connectors, consolidations, evaluations, knowledge_bases, knowledge_documents, knowledge_aliases TO idp_cmi_app;
GRANT UPDATE (acl_subjects) ON consolidations, ingest_jobs TO idp_cmi_app;
GRANT UPDATE (manager_subjects) ON knowledge_bases TO idp_cmi_app;
GRANT UPDATE (members, updated_by) ON units TO idp_cmi_app;
GRANT UPDATE (updated_by) ON tenant_policies TO idp_cmi_app;
GRANT UPDATE (requested_by) ON knowledge_conversions TO idp_cmi_app;
