-- idp-cmi schema v22 (ADR-0001 D81): KB5, the upload and management page.
--
-- * knowledge_documents.status 'duplicate': a version that was written for an original that another document of the base
--   already holds (same SHA-256). It keeps no text, no original and no conversion, and is not counted against the quota.
-- * knowledge_aliases: (base, alias uri) -> the version that holds the content. One row per alias uri. The duplicate version
--   it was made from is kept so that erasing the canonical document erases that version too.
-- * knowledge_reports: a member's report on a source. The words are the reporter's personal data (erased with the reporter);
--   the report goes when its document is erased.
-- * knowledge_imports and knowledge_import_entries: the background job that expands a zip, and what became of each entry.
--   The archive itself waits in the object store (zip_key) so that the job survives a restart.
-- * projection_events.processed_reason 'duplicate': the chunk events of a version that became a duplicate.
-- All of the new tables follow the others: row-level security enabled and forced, a policy by tenant. The import worker
-- claims across tenants under its own role (app.role = 'importer'), as the conversion worker does.

ALTER TABLE knowledge_documents DROP CONSTRAINT knowledge_documents_status_check;
ALTER TABLE knowledge_documents ADD CONSTRAINT knowledge_documents_status_check CHECK (status IN ('active', 'superseded', 'revoked', 'expired', 'pending', 'duplicate'));
ALTER TABLE projection_events DROP CONSTRAINT projection_events_processed_reason_check;
ALTER TABLE projection_events ADD CONSTRAINT projection_events_processed_reason_check CHECK (processed_reason IN ('erased', 'duplicate'));

-- the lookup of the dedupe: the versions of a base that hold an original of this digest
CREATE INDEX knowledge_documents_original_sha ON knowledge_documents (knowledge_base_id, original_sha256) WHERE original_sha256 IS NOT NULL;

CREATE TABLE knowledge_aliases (
  tenant_id             uuid NOT NULL REFERENCES tenants(id),
  knowledge_base_id     uuid NOT NULL REFERENCES knowledge_bases(id),
  alias_uri             text NOT NULL,
  document_id           uuid NOT NULL REFERENCES knowledge_documents(id),
  duplicate_document_id uuid NOT NULL REFERENCES knowledge_documents(id),
  created_by            text NOT NULL,
  created_at            timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (knowledge_base_id, alias_uri)
);
CREATE INDEX knowledge_aliases_document ON knowledge_aliases (document_id);
CREATE INDEX knowledge_aliases_duplicate ON knowledge_aliases (duplicate_document_id);

CREATE TABLE knowledge_reports (
  id                uuid PRIMARY KEY,
  tenant_id         uuid NOT NULL REFERENCES tenants(id),
  document_id       uuid NOT NULL REFERENCES knowledge_documents(id),
  knowledge_base_id uuid NOT NULL REFERENCES knowledge_bases(id),
  where_text        text NOT NULL DEFAULT '' CHECK (char_length(where_text) <= 1000),
  text              text NOT NULL CHECK (char_length(text) <= 2000),
  reported_by       text NOT NULL,
  reported_at       timestamptz NOT NULL DEFAULT now(),
  status            text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved')),
  resolved_by       text,
  resolved_at       timestamptz,
  note              text NOT NULL DEFAULT '' CHECK (char_length(note) <= 2000)
);
CREATE INDEX knowledge_reports_document ON knowledge_reports (document_id);
CREATE INDEX knowledge_reports_reporter ON knowledge_reports (tenant_id, reported_by);
CREATE INDEX knowledge_reports_base ON knowledge_reports (tenant_id, knowledge_base_id, status);

CREATE TABLE knowledge_imports (
  id             uuid PRIMARY KEY,
  tenant_id      uuid NOT NULL REFERENCES tenants(id),
  knowledge_base text NOT NULL,                 -- as asked: a base name, or me
  path_prefix    text NOT NULL DEFAULT '',
  defaults       jsonb NOT NULL DEFAULT '{}',   -- docType, validFrom, owner, reviewDue, entities, sensitivity
  visibility     jsonb NOT NULL DEFAULT '{}',   -- who asked, with the rights the request was made with
  requested_by   text NOT NULL,
  state          text NOT NULL DEFAULT 'uploading' CHECK (state IN ('uploading', 'queued', 'running', 'done', 'failed')),
  error          text NOT NULL DEFAULT '',
  zip_key        text,                          -- the archive in the object store, until the job ends
  zip_bytes      bigint NOT NULL,
  attempts       int NOT NULL DEFAULT 0,
  started_at     timestamptz,                   -- the first claim: the wall time of the job counts from it
  claimed_at     timestamptz,                   -- the latest claim: tenants are served in turn by it
  lease_owner    text,
  lease_until    timestamptz,
  created_at     timestamptz NOT NULL DEFAULT now(),
  updated_at     timestamptz NOT NULL DEFAULT now(),
  finished_at    timestamptz
);
CREATE INDEX knowledge_imports_claim ON knowledge_imports (created_at) WHERE state IN ('queued', 'running');
CREATE INDEX knowledge_imports_requester ON knowledge_imports (tenant_id, requested_by);

CREATE TABLE knowledge_import_entries (
  import_id        uuid NOT NULL REFERENCES knowledge_imports(id) ON DELETE CASCADE,
  tenant_id        uuid NOT NULL REFERENCES tenants(id),
  seq              int NOT NULL,                -- the entry's place in the archive
  path             text NOT NULL,
  uri              text NOT NULL DEFAULT '',
  state            text NOT NULL DEFAULT 'running' CHECK (state IN ('running', 'imported', 'duplicate', 'error')),
  document_id      uuid,
  duplicate_of_id  uuid,
  duplicate_of_uri text NOT NULL DEFAULT '',
  error            text NOT NULL DEFAULT '',
  bytes            bigint NOT NULL DEFAULT 0,   -- what the entry expanded to: the sum is the archive's total across restarts
  updated_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (import_id, seq)
);
CREATE INDEX knowledge_import_entries_document ON knowledge_import_entries (document_id) WHERE document_id IS NOT NULL;

ALTER TABLE knowledge_aliases ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge_aliases FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON knowledge_aliases USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());
ALTER TABLE knowledge_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON knowledge_reports USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());
ALTER TABLE knowledge_imports ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge_imports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON knowledge_imports USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());
CREATE POLICY importer ON knowledge_imports USING (current_setting('app.role', true) = 'importer');
ALTER TABLE knowledge_import_entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge_import_entries FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON knowledge_import_entries USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());
CREATE POLICY importer ON knowledge_import_entries USING (current_setting('app.role', true) = 'importer');

GRANT SELECT, INSERT, UPDATE, DELETE ON knowledge_aliases, knowledge_reports, knowledge_imports, knowledge_import_entries TO idp_cmi_app;
