-- idp-cmi schema v26 (ADR-0001 D96): the background roles may do what their code does, and nothing more.
--
-- app.role is only a session variable: whatever can run SQL as the application role can set it, so the width of a role's policy is
-- what a bug in a background job, or an injection in a tenant path, can do across tenants. Until now the policies of embedder,
-- converter, importer and the rest of the sweeper's were FOR ALL with no check.
--
-- * Policies are split by command: a role reads what it reads, and updates or deletes what it updates or deletes. No role inserts.
--   No code touches knowledge_import_entries as the importer, so that policy is gone.
-- * A policy does not see columns: a trigger per (table, role) names the columns that role may change; any other column, a new one
--   included, is refused (42501). The triggers run only under their role: tenant paths and the schema owner are not affected.
-- * Where pgvector is installed, the guards of memory_records and knowledge_chunks fire before the triggers that keep embedding_v
--   (names sort first), so the copy changes only as the array does; a statement that writes embedding_v itself is refused.
--
-- No statement of the release before this one changes: they stay allowed.

-- embedder: reads rows to embed them, writes back the vector or the failure, and works the projection events
DROP POLICY embedder ON memory_records;
CREATE POLICY embedder_read ON memory_records FOR SELECT USING (current_setting('app.role', true) = 'embedder');
CREATE POLICY embedder_update ON memory_records FOR UPDATE
  USING (current_setting('app.role', true) = 'embedder') WITH CHECK (current_setting('app.role', true) = 'embedder');

DROP POLICY embedder_chunks ON knowledge_chunks;
CREATE POLICY embedder_chunks_read ON knowledge_chunks FOR SELECT USING (current_setting('app.role', true) = 'embedder');
CREATE POLICY embedder_chunks_update ON knowledge_chunks FOR UPDATE
  USING (current_setting('app.role', true) = 'embedder') WITH CHECK (current_setting('app.role', true) = 'embedder');

DROP POLICY embedder_docs ON knowledge_documents;
CREATE POLICY embedder_docs_read ON knowledge_documents FOR SELECT USING (current_setting('app.role', true) = 'embedder');

DROP POLICY embedder ON tenant_policies;
CREATE POLICY embedder_read ON tenant_policies FOR SELECT USING (current_setting('app.role', true) = 'embedder');

DROP POLICY projector ON projection_events;
CREATE POLICY projector_read ON projection_events FOR SELECT USING (current_setting('app.role', true) = 'embedder');
CREATE POLICY projector_update ON projection_events FOR UPDATE
  USING (current_setting('app.role', true) = 'embedder') WITH CHECK (current_setting('app.role', true) = 'embedder');

-- The two guards that run for every vector written compare records, not jsonb: a copy of NEW with the allowed columns set back to
-- OLD's must be the same record image as OLD (*<> needs no equality operator of a column's type and does not serialize the vector).
-- A column that is added later is compared too, so it stays refused.
CREATE FUNCTION memory_records_embedder_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE chk record;
BEGIN
  chk := NEW;
  chk.embedding := OLD.embedding;
  chk.embedding_model := OLD.embedding_model;
  chk.embed_error := OLD.embed_error;
  chk.embed_error_model := OLD.embed_error_model;
  chk.embed_attempts := OLD.embed_attempts;
  chk.embed_retry_at := OLD.embed_retry_at;
  IF chk *<> OLD THEN
    RAISE EXCEPTION 'the embedder may write the vector of a record, not its content' USING ERRCODE = '42501';
  END IF;
  IF NEW.embedding IS NOT NULL AND NEW.embedding IS DISTINCT FROM OLD.embedding AND (NEW.status <> 'active' OR NEW.erasure_id IS NOT NULL) THEN
    RAISE EXCEPTION 'the embedder may give a vector only to an active record that is not under erasure' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER memory_records_embedder_guard BEFORE UPDATE ON memory_records
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'embedder') EXECUTE FUNCTION memory_records_embedder_guard();

CREATE FUNCTION knowledge_chunks_embedder_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE chk record;
BEGIN
  chk := NEW;
  chk.embedding := OLD.embedding;
  chk.embedding_model := OLD.embedding_model;
  chk.embed_error := OLD.embed_error;
  chk.embed_error_model := OLD.embed_error_model;
  chk.embed_attempts := OLD.embed_attempts;
  chk.embed_retry_at := OLD.embed_retry_at;
  IF chk *<> OLD THEN
    RAISE EXCEPTION 'the embedder may write the vector of a chunk, not its content' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER knowledge_chunks_embedder_guard BEFORE UPDATE ON knowledge_chunks
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'embedder') EXECUTE FUNCTION knowledge_chunks_embedder_guard();

CREATE FUNCTION projection_events_embedder_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (to_jsonb(NEW) - 'processed_at' - 'attempts' - 'claimed_until' - 'claim_token')
     IS DISTINCT FROM (to_jsonb(OLD) - 'processed_at' - 'attempts' - 'claimed_until' - 'claim_token') THEN
    RAISE EXCEPTION 'the embedder may claim and finish a projection event, not change what it says' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER projection_events_embedder_guard BEFORE UPDATE ON projection_events
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'embedder') EXECUTE FUNCTION projection_events_embedder_guard();

-- converter: claims jobs that are due, fails the dead ones, forgets tickets that have expired. The guard holds the times the claim
-- statements have: a job that is leased, or waits for its retry time, is not this role's to touch.
DROP POLICY converter ON knowledge_conversions;
CREATE POLICY converter_read ON knowledge_conversions FOR SELECT USING (current_setting('app.role', true) = 'converter');
CREATE POLICY converter_update ON knowledge_conversions FOR UPDATE
  USING (current_setting('app.role', true) = 'converter' AND state IN ('queued', 'running'))
  WITH CHECK (current_setting('app.role', true) = 'converter' AND state IN ('running', 'failed'));

DROP POLICY converter ON knowledge_ticket_uses;
CREATE POLICY converter_read ON knowledge_ticket_uses FOR SELECT
  USING (current_setting('app.role', true) = 'converter' AND expires_at < now());
CREATE POLICY converter_delete ON knowledge_ticket_uses FOR DELETE
  USING (current_setting('app.role', true) = 'converter' AND expires_at < now());

CREATE FUNCTION knowledge_conversions_converter_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT ((OLD.state = 'queued' AND NEW.state = 'running')
       OR (OLD.state = 'running' AND NEW.state IN ('running', 'failed'))) THEN
    RAISE EXCEPTION 'the converter may only claim a job or fail a dead one (% -> %)', OLD.state, NEW.state USING ERRCODE = '42501';
  END IF;
  IF (OLD.state = 'running' AND (OLD.lease_until < now()) IS NOT TRUE)
     OR (OLD.state = 'queued' AND (OLD.next_attempt_at <= now()) IS NOT TRUE) THEN
    RAISE EXCEPTION 'the converter may not touch a job that is leased or not yet due' USING ERRCODE = '42501';
  END IF;
  IF (to_jsonb(NEW) - 'state' - 'lease_owner' - 'lease_until' - 'attempts' - 'started_at' - 'finished_at' - 'updated_at' - 'error_code' - 'error_detail' - 'result_key' - 'result_sha256' - 'result_bytes')
     IS DISTINCT FROM (to_jsonb(OLD) - 'state' - 'lease_owner' - 'lease_until' - 'attempts' - 'started_at' - 'finished_at' - 'updated_at' - 'error_code' - 'error_detail' - 'result_key' - 'result_sha256' - 'result_bytes') THEN
    RAISE EXCEPTION 'the converter may change the state of a job, not what it converts' USING ERRCODE = '42501';
  END IF;
  IF (NEW.result_key IS NOT NULL AND NEW.result_key IS DISTINCT FROM OLD.result_key)
     OR (NEW.result_sha256 IS NOT NULL AND NEW.result_sha256 IS DISTINCT FROM OLD.result_sha256)
     OR (NEW.result_bytes IS NOT NULL AND NEW.result_bytes IS DISTINCT FROM OLD.result_bytes) THEN
    RAISE EXCEPTION 'the converter may drop the result of a job, not set it' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER knowledge_conversions_converter_guard BEFORE UPDATE ON knowledge_conversions
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'converter') EXECUTE FUNCTION knowledge_conversions_converter_guard();

-- importer: claims jobs, fails the dead ones and the uploads that never ended (after an hour, as the sweep does). A leased job is
-- not this role's to touch.
DROP POLICY importer ON knowledge_imports;
CREATE POLICY importer_read ON knowledge_imports FOR SELECT USING (current_setting('app.role', true) = 'importer');
CREATE POLICY importer_update ON knowledge_imports FOR UPDATE
  USING (current_setting('app.role', true) = 'importer' AND state IN ('uploading', 'queued', 'running'))
  WITH CHECK (current_setting('app.role', true) = 'importer' AND state IN ('running', 'failed'));

DROP POLICY importer ON knowledge_import_entries;

CREATE FUNCTION knowledge_imports_importer_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT ((OLD.state = 'queued' AND NEW.state = 'running')
       OR (OLD.state = 'running' AND NEW.state IN ('running', 'failed'))
       OR (OLD.state = 'uploading' AND NEW.state = 'failed')) THEN
    RAISE EXCEPTION 'the importer may only claim a job, or fail a dead one or an upload that never ended (% -> %)', OLD.state, NEW.state USING ERRCODE = '42501';
  END IF;
  IF (OLD.state = 'running' AND (OLD.lease_until < now()) IS NOT TRUE)
     OR (OLD.state = 'uploading' AND (OLD.created_at < now() - interval '1 hour') IS NOT TRUE) THEN
    RAISE EXCEPTION 'the importer may not touch a job that is leased or an upload that may still end' USING ERRCODE = '42501';
  END IF;
  IF (to_jsonb(NEW) - 'state' - 'error' - 'lease_owner' - 'lease_until' - 'attempts' - 'finished_at' - 'updated_at' - 'claimed_at' - 'started_at')
     IS DISTINCT FROM (to_jsonb(OLD) - 'state' - 'error' - 'lease_owner' - 'lease_until' - 'attempts' - 'finished_at' - 'updated_at' - 'claimed_at' - 'started_at') THEN
    RAISE EXCEPTION 'the importer may change the state of a job, not its archive or its owner' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER knowledge_imports_importer_guard BEFORE UPDATE ON knowledge_imports
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'importer') EXECUTE FUNCTION knowledge_imports_importer_guard();

-- sweeper: expires records that are due, and forgets idempotency keys past their window (D19)
DROP POLICY sweeper ON memory_records;
CREATE POLICY sweeper_read ON memory_records FOR SELECT
  USING (current_setting('app.role', true) = 'sweeper' AND valid_until IS NOT NULL AND valid_until <= now());
CREATE POLICY sweeper_update ON memory_records FOR UPDATE
  USING (current_setting('app.role', true) = 'sweeper' AND valid_until IS NOT NULL AND valid_until <= now() AND status = 'active')
  WITH CHECK (current_setting('app.role', true) = 'sweeper' AND status = 'expired');

CREATE FUNCTION memory_records_sweeper_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT (OLD.status = 'active' AND NEW.status = 'expired' AND NEW.version = OLD.version + 1) THEN
    RAISE EXCEPTION 'the sweeper may only expire an active record (% -> %)', OLD.status, NEW.status USING ERRCODE = '42501';
  END IF;
  IF (to_jsonb(NEW) - 'status' - 'version') IS DISTINCT FROM (to_jsonb(OLD) - 'status' - 'version') THEN
    RAISE EXCEPTION 'the sweeper may change the status of a record, not its content' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER memory_records_sweeper_guard BEFORE UPDATE ON memory_records
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'sweeper') EXECUTE FUNCTION memory_records_sweeper_guard();

DROP POLICY sweeper ON idempotency_keys;
CREATE POLICY sweeper_read ON idempotency_keys FOR SELECT
  USING (current_setting('app.role', true) = 'sweeper' AND created_at < now() - interval '24 hours');
CREATE POLICY sweeper_delete ON idempotency_keys FOR DELETE
  USING (current_setting('app.role', true) = 'sweeper' AND created_at < now() - interval '24 hours');
