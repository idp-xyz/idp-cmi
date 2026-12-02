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
  ADD COLUMN request_hmac   text;         -- HMAC of the request under the tenant key: the same key with another request is a conflict
CREATE UNIQUE INDEX erasures_one_per_subject ON erasures (tenant_id, subject_hmac) WHERE subject_hmac IS NOT NULL;
CREATE UNIQUE INDEX erasures_one_per_key ON erasures (tenant_id, requested_by, idem_key) WHERE idem_key IS NOT NULL;
CREATE INDEX erasures_subject_open ON erasures (tenant_id, subject_hmac) WHERE subject_hmac IS NOT NULL AND status IN ('pending', 'running', 'failed');

-- erasures made before: the reason becomes its digest (also inside the selector), the subject leaves the selector (an unfinished one
-- keeps it as subject_plain until it is verified). As in 0013, row-level security is off for this statement, so a schema owner that is
-- not a superuser sees the rows.
ALTER TABLE erasures NO FORCE ROW LEVEL SECURITY;
UPDATE erasures SET reason_sha256 = encode(sha256(convert_to(reason, 'UTF8')), 'hex'), reason = '',
  subject_plain = CASE WHEN status <> 'verified' THEN selector ->> 'subject' END,
  selector = selector - 'subject' - 'reason', approved_by = requested_by, approved_at = created_at;
ALTER TABLE erasures FORCE ROW LEVEL SECURITY;

-- what a subject erasure takes the subject's name out of in rows that stay (column grants: the service may not rewrite anything else)
GRANT UPDATE (created_by) ON sources, connectors, consolidations, evaluations, knowledge_bases, knowledge_documents, knowledge_aliases TO idp_cmi_app;
GRANT UPDATE (acl_subjects) ON consolidations, ingest_jobs TO idp_cmi_app;
GRANT UPDATE (manager_subjects) ON knowledge_bases TO idp_cmi_app;
GRANT UPDATE (members, updated_by) ON units TO idp_cmi_app;
GRANT UPDATE (updated_by) ON tenant_policies TO idp_cmi_app;
GRANT UPDATE (requested_by) ON knowledge_conversions TO idp_cmi_app;
