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
