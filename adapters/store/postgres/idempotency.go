package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"
)

// IdempotencyKeyRE bounds a caller's key.
var IdempotencyKeyRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func validIdempotencyKey(key string) error {
	if !IdempotencyKeyRE.MatchString(key) {
		return fail("INVALID", "Idempotency-Key must match %s", IdempotencyKeyRE.String())
	}
	return nil
}

// keyedAnswer is the answer that is kept with a key.
type keyedAnswer struct {
	status   int
	response json.RawMessage
}

// storedAnswer is the answer kept under the key for this request: nil when the key is free, a CONFLICT when it was used for another request.
func storedAnswer(ctx context.Context, tx pgx.Tx, subject, key, requestHash string) (*keyedAnswer, error) {
	var a keyedAnswer
	var hash string
	var response []byte
	err := tx.QueryRow(ctx, `SELECT request_sha256, status, response FROM idempotency_keys WHERE subject = $1 AND key = $2`, subject, key).Scan(&hash, &a.status, &response)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if hash != requestHash {
		return nil, fail("CONFLICT", "Idempotency-Key %s was used for a different request", key)
	}
	a.response = response
	return &a, nil
}

// Idempotent runs write for a caller's key (ADR-0001 D19): the first call stores write's answer,
// a repeat with the same request replays it (replayed = true), a repeat with another request is a
// CONFLICT. Only successful answers (2xx) are recorded; a failed write may be retried with the key.
//
// It is NOT atomic: the lookup, the write and the key are three transactions, so a write whose key was not saved is written again by a retry,
// and two requests with one key at once both write. It is for documents only, whose write calls the embedding endpoint before its
// transaction, which none may span (D80). Memory is written with WriteMemoryOnce (D100).
func (s *Store) Idempotent(ctx context.Context, tenant, subject, key, requestHash string, write func() (int, any, error)) (status int, body any, replayed bool, err error) {
	if err := validIdempotencyKey(key); err != nil {
		return 0, nil, false, err
	}
	var stored *keyedAnswer
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		stored, err = storedAnswer(ctx, tx, subject, key, requestHash)
		return err
	})
	if err != nil {
		return 0, nil, false, err
	}
	if stored != nil {
		return stored.status, stored.response, true, nil
	}
	status, body, err = write()
	if err != nil || status < 200 || status > 299 {
		return status, body, false, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, false, err
	}
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			tenant, subject, key, requestHash, status, raw)
		return err
	})
	return status, json.RawMessage(raw), false, err
}
