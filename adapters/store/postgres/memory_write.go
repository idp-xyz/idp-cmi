package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
)

// writeTx is a tenant's transaction that writes memory, with what it wrote that gets a vector. insertMemory is its method, and Store.writing is
// the one place that makes a writeTx and embeds what it holds once it is committed: a new caller of insertMemory cannot forget that step, nor
// take it inside the transaction (D80, D101).
type writeTx struct {
	s       *Store
	tx      pgx.Tx
	tenant  string
	toEmbed []writtenRecord
}

// writtenRecord is a memory record as it was written, and its text for the embedder.
type writtenRecord struct {
	id      string
	version int
	status  string
	text    string
}

// writing runs write in a transaction of the tenant and embeds, after the commit, what it wrote. A transaction that is undone embeds nothing: its
// texts do not go to the embedding endpoint.
func (s *Store) writing(ctx context.Context, opts pgx.TxOptions, tenant string, write func(*writeTx) error) error {
	w := &writeTx{s: s, tenant: tenant}
	err := s.inTenant(ctx, opts, tenant, func(tx pgx.Tx) error {
		w.tx = tx
		return write(w)
	})
	if err != nil {
		return err
	}
	s.embedWritten(ctx, tenant, w.toEmbed)
	return nil
}

// MemoryTx is a transaction that writes memory. Its methods are the only way to write a record or a fact from outside this package, and a
// MemoryTx is only had inside WriteMemory or WriteMemoryOnce: a caller cannot commit a record apart from the Idempotency-Key it was sent
// with (D100), because there is nothing to call that would.
type MemoryTx struct{ w *writeTx }

// CreateMemory appends a record. The writer's ceiling bounds the record's sensitivity; the policy's default TTL applies when no validUntil
// was given.
func (m MemoryTx) CreateMemory(ctx context.Context, in cmi.MemoryRecord, by, ceiling string) (*cmi.MemoryRecord, error) {
	return m.w.insertMemory(ctx, in, by, ceiling)
}

// UpsertFact writes the fact in `in` (its scope, content, provenance, sensitivity ...) under key and value (D41).
func (m MemoryTx) UpsertFact(ctx context.Context, in cmi.MemoryRecord, key, value, by, ceiling string) (*FactOutcome, error) {
	return m.w.upsertFact(ctx, in, key, value, by, ceiling)
}

// WriteMemory runs write in one transaction of the tenant.
func (s *Store) WriteMemory(ctx context.Context, tenant string, write func(MemoryTx) error) error {
	return s.writing(ctx, pgx.TxOptions{}, tenant, func(w *writeTx) error { return write(MemoryTx{w}) })
}

// WriteMemoryOnce is WriteMemory under a caller's Idempotency-Key (once). write may run twice.
func (s *Store) WriteMemoryOnce(ctx context.Context, tenant, subject, key, requestHash string, write func(MemoryTx) (int, any, error)) (status int, body any, replayed bool, err error) {
	return s.once(ctx, tenant, subject, key, requestHash, func(w *writeTx) (int, any, error) { return write(MemoryTx{w}) })
}

// errRefused undoes the transaction of a write that was answered with something other than a 2xx; the answer stands.
var errRefused = errors.New("not a 2xx")

// idempotencyKeyPK is the constraint that a key saved by someone else meanwhile violates.
const idempotencyKeyPK = "idempotency_keys_pkey"

// once runs a write under a caller's Idempotency-Key (D19, D100, D101): what write stored and the key, with write's answer, are one
// transaction, so either both are there or neither. A repeat with the same request gives that answer again (replayed), a repeat with another
// request is a CONFLICT, and two requests with one key at once wait for each other. An error, an answer that is not a 2xx and a caller who
// leaves undo everything and leave the key free. It is the only way to save a key: every write that takes one goes through here.
//
// write may run twice: a replica of an older release does not take the lock (before D100; for documents before D101), and when it saves the
// key first, this transaction is undone and run again, and then finds the answer. A second clash is returned as it is, a failure: never a
// CONFLICT, which HOST takes as "already written".
func (s *Store) once(ctx context.Context, tenant, subject, key, requestHash string, write func(*writeTx) (int, any, error)) (status int, body any, replayed bool, err error) {
	if err := validIdempotencyKey(key); err != nil {
		return 0, nil, false, err
	}
	status, body, replayed, err = s.tryOnce(ctx, tenant, subject, key, requestHash, write)
	if isUniqueViolation(err) && constraintOf(err) == idempotencyKeyPK {
		status, body, replayed, err = s.tryOnce(ctx, tenant, subject, key, requestHash, write)
	}
	return status, body, replayed, err
}

func (s *Store) tryOnce(ctx context.Context, tenant, subject, key, requestHash string, write func(*writeTx) (int, any, error)) (status int, body any, replayed bool, err error) {
	// READ COMMITTED, whatever the server's default is: the lookup has to see what was committed while this transaction waited for the lock
	err = s.writing(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, tenant, func(w *writeTx) error {
		// The two-integer form is a key space of its own: every other advisory lock here is of the one-bigint form. Two keys with the same hash
		// only wait for each other.
		if _, err := w.tx.Exec(ctx, `SELECT pg_advisory_xact_lock(72096, hashtext($1))`, tenant+"|"+subject+"|"+key); err != nil {
			return err
		}
		stored, err := storedAnswer(ctx, w.tx, subject, key, requestHash) // a statement of its own, after the lock: a statement sees what was committed when it began
		if err != nil {
			return err
		}
		if stored != nil {
			status, body, replayed = stored.status, stored.response, true
			return nil
		}
		status, body, err = write(w)
		if err != nil {
			return err
		}
		if status < 200 || status > 299 {
			return errRefused
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		body = json.RawMessage(raw)
		_, err = w.tx.Exec(ctx, `INSERT INTO idempotency_keys (tenant_id, subject, key, request_sha256, status, response) VALUES ($1, $2, $3, $4, $5, $6)`,
			tenant, subject, key, requestHash, status, raw)
		return err
	})
	if errors.Is(err, errRefused) {
		return status, body, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	return status, body, replayed, nil
}
