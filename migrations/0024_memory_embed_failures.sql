-- idp-cmi schema v24 (ADR-0001 D83): a memory record the embedder cannot take is recorded and skipped, as a chunk is (0015).
-- embed_error / embed_error_model: the embedder refused this text itself (400, 413, 422); skipped for the model named, tried again
-- when the model changes or an administrator clears it. embed_attempts / embed_retry_at: a transient failure counts an attempt and
-- sets the time of the next one (10 s, doubling, at most an hour).
ALTER TABLE memory_records ADD COLUMN embed_error text, ADD COLUMN embed_error_model text,
  ADD COLUMN embed_attempts int NOT NULL DEFAULT 0, ADD COLUMN embed_retry_at timestamptz;
