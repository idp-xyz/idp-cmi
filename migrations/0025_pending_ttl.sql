-- idp-cmi schema v25 (ADR-0001 D95): a version that waits for its original is withdrawn when it sees no activity for pendingTTL.
--
-- * knowledge_documents_pending: the sweeper's look at the pending versions, oldest first. A plain partial index: it changes no
--   statement of a binary that does not know it, so the migration may run while the previous release is serving; building it
--   blocks writes to knowledge_documents for the few seconds that takes, as the other indexes of this schema did.
-- * The sweeper role (app.role = 'sweeper') could until now read, write and insert any row of knowledge_documents (policy sweeper_docs,
--   FOR ALL, no check). It is narrowed to what the sweeper does: read; and change a version that is active or pending, to expired or
--   revoked; and a trigger allows exactly active -> expired and pending -> revoked (never a version under erasure), touching nothing
--   but the status, the revision and the revoked_* columns. The release before this one expires active versions with the same
--   statement, which stays allowed.
-- * knowledge_conversions: the sweeper reads the jobs (to see a running one), nothing more.

CREATE INDEX knowledge_documents_pending ON knowledge_documents (created_at) WHERE status = 'pending';

DROP POLICY sweeper_docs ON knowledge_documents;
CREATE POLICY sweeper_docs_read ON knowledge_documents FOR SELECT USING (current_setting('app.role', true) = 'sweeper');
CREATE POLICY sweeper_docs_update ON knowledge_documents FOR UPDATE
  USING (current_setting('app.role', true) = 'sweeper' AND status IN ('active', 'pending'))
  WITH CHECK (current_setting('app.role', true) = 'sweeper' AND status IN ('expired', 'revoked'));

CREATE FUNCTION knowledge_documents_sweeper_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT ((OLD.status = 'active' AND NEW.status = 'expired')
       OR (OLD.status = 'pending' AND NEW.status = 'revoked' AND OLD.erasure_id IS NULL)) THEN
    RAISE EXCEPTION 'the sweeper may only expire an active version or withdraw a pending one (% -> %)', OLD.status, NEW.status USING ERRCODE = '42501';
  END IF;
  IF (to_jsonb(NEW) - 'status' - 'revision' - 'revoked_at' - 'revoked_by' - 'revoked_reason' - 'in_force_since')
     IS DISTINCT FROM (to_jsonb(OLD) - 'status' - 'revision' - 'revoked_at' - 'revoked_by' - 'revoked_reason' - 'in_force_since') THEN
    RAISE EXCEPTION 'the sweeper may change the status of a version, not its content' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER knowledge_documents_sweeper_guard BEFORE UPDATE ON knowledge_documents
  FOR EACH ROW WHEN (current_setting('app.role', true) = 'sweeper') EXECUTE FUNCTION knowledge_documents_sweeper_guard();

CREATE POLICY sweeper ON knowledge_conversions FOR SELECT USING (current_setting('app.role', true) = 'sweeper');
