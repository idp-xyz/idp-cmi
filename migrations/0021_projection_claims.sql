-- idp-cmi schema v21 (ADR-0001 D80): the projection claims events instead of holding their rows locked across the embedder call.
-- claimed_until is the end of a worker's lease; claim_token says whose claim it is (the worker's write marks the event processed only
-- while the token is still its own, and an erasure that retired the event meanwhile is left alone).
ALTER TABLE projection_events ADD COLUMN claimed_until timestamptz, ADD COLUMN claim_token text;
-- the claim query takes the oldest pending events in id order (projection_events_pending) and skips those with a live lease; this
-- index finds the leases that have run out
CREATE INDEX projection_events_claimed ON projection_events (claimed_until) WHERE processed_at IS NULL AND claimed_until IS NOT NULL;
