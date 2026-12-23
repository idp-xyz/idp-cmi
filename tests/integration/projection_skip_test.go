package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/embedding"
)

// ADR-0001 D102: the projection embeds what has no vector of the current model, as the backfill does, and nothing else; and the vector of a chunk
// is held to the tenant's ceiling when it is written, as a record's is (D101).

// loops are the two that embed in the background.
var loops = map[string]func(*env) (int, error){
	"the projection": func(e *env) (int, error) { return e.store.Project(context.Background(), 200) },
	"the backfill":   func(e *env) (int, error) { return e.store.BackfillEmbeddings(context.Background(), 200) },
}

// skipSetup is an environment with a record and a document of a few chunks, written with the embedder or without one. rows is how many
// vectors they take, and so how many events they queued.
func skipSetup(t *testing.T, withEmbedder bool) (e *env, conn *pgx.Conn, rows int) {
	t.Helper()
	e = newEnv(t)
	retireSetup(e)
	e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("internal"))
	if !withEmbedder {
		e.store.Embedder = nil
	}
	e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "r1", "tenant", "", "a record of the skip test", "internal", e.now))
	e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://skip", "", longText("skip", 60)))
	conn = retireOwner(e, t)
	rows = 1 + count(t, conn, `SELECT count(*) FROM knowledge_chunks`)
	if rows < 3 {
		t.Fatalf("%d rows: the document should have more than one chunk", rows)
	}
	if n := count(t, conn, `SELECT count(*) FROM projection_events WHERE processed_at IS NULL`); n != rows {
		t.Fatalf("%d events for %d rows", n, rows)
	}
	return e, conn, rows
}

// markVectors puts a vector on every row that no text has here: the double is deterministic, so a vector made again would look like the one of the
// write.
func markVectors(t *testing.T, conn *pgx.Conn, model any) {
	t.Helper()
	marker := make([]float32, 64)
	marker[0], marker[63] = 0.6, 0.8
	for _, table := range []string{"memory_records", "knowledge_chunks"} {
		if _, err := conn.Exec(context.Background(), `UPDATE `+table+` SET embedding = $1, embedding_model = $2`, marker, model); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	markedRows = `SELECT (SELECT count(*) FROM memory_records WHERE embedding[1] = 0.6::real AND embedding[64] = 0.8::real) + (SELECT count(*) FROM knowledge_chunks WHERE embedding[1] = 0.6::real AND embedding[64] = 0.8::real)`
	openEvents = `SELECT count(*) FROM projection_events WHERE processed_at IS NULL`
	vectorRows = `SELECT (SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL AND embedding_model = 'fake-bow') + (SELECT count(*) FROM knowledge_chunks WHERE embedding IS NOT NULL AND embedding_model = 'fake-bow')`
)

func TestTheProjectionLeavesARowThatHasItsVector(t *testing.T) {
	e, conn, rows := skipSetup(t, true)
	if n := count(t, conn, vectorRows); n != rows {
		t.Fatalf("%d of %d rows have their vector from the write", n, rows)
	}
	markVectors(t, conn, e.embedder.Model())
	embedder := &countingEmbedder{inner: e.embedder}
	e.store.Embedder = embedder
	n, err := e.store.Project(context.Background(), 200)
	if err != nil || n != rows {
		t.Errorf("%d events done (%v), want %d: an event that needs no vector counts too", n, err, rows)
	}
	if embedder.n() != 0 {
		t.Errorf("%d texts were embedded again", embedder.n())
	}
	if n := count(t, conn, markedRows); n != rows {
		t.Errorf("%d of %d rows still have the vector they had", n, rows)
	}
	if n := count(t, conn, openEvents); n != 0 {
		t.Errorf("%d events are open", n)
	}
	if n := count(t, conn, `SELECT count(*) FROM projection_events WHERE attempts <> 1 OR processed_reason IS NOT NULL`); n != 0 {
		t.Errorf("%d events are not done the ordinary way", n)
	}
}

// A vector of another model is none: nor is one of which the model is not known, which no comparison may let through as "has its vector" or
// lose as "the row is gone".
func TestTheProjectionReplacesAVectorOfAnotherModel(t *testing.T) {
	for name, model := range map[string]any{"another model": "another", "no model": nil} {
		t.Run(name, func(t *testing.T) {
			e, conn, rows := skipSetup(t, true)
			markVectors(t, conn, model)
			embedder := &countingEmbedder{inner: e.embedder}
			e.store.Embedder = embedder
			if n, err := e.store.Project(context.Background(), 200); err != nil || n != rows {
				t.Errorf("%d events done (%v), want %d", n, err, rows)
			}
			if embedder.n() != rows {
				t.Errorf("%d texts were embedded, want %d", embedder.n(), rows)
			}
			if with, marked := count(t, conn, vectorRows), count(t, conn, markedRows); with != rows || marked != 0 {
				t.Errorf("%d of %d rows have a vector of the current model, %d still have the old one", with, rows, marked)
			}
		})
	}
}

// A candidate is not projected (its vector is the write's, D101): without one it stays without, and its event is done.
func TestTheProjectionDoesNotEmbedACandidate(t *testing.T) {
	e := newEnv(t)
	retireSetup(e)
	m := memory("assistant", "r1", "subject", "carol", "a candidate", "internal", e.now)
	m["status"] = "candidate"
	e.must(201, "POST", "/v1/memory/records", "bob", m)
	conn := retireOwner(e, t)
	if _, err := conn.Exec(context.Background(), `UPDATE memory_records SET embedding = NULL, embedding_model = NULL`); err != nil {
		t.Fatal(err)
	}
	embedder := &countingEmbedder{inner: e.embedder}
	e.store.Embedder = embedder
	if n, err := e.store.Project(context.Background(), 200); err != nil || n != 1 || embedder.n() != 0 {
		t.Errorf("%d events done, %d texts embedded (%v), want 1 and none", n, embedder.n(), err)
	}
	if n := count(t, conn, vectorRows) + count(t, conn, openEvents); n != 0 {
		t.Errorf("a vector or an open event is there")
	}
}

// The ceiling is lowered while the chunks are embedded: they get no vector. The control says that they do get one otherwise.
func TestTheLoopsWriteNoChunkVectorAboveACeilingLoweredMeanwhile(t *testing.T) {
	for name, pass := range loops {
		for _, lowered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, lowered: %v", name, lowered), func(t *testing.T) {
				e, conn, rows := skipSetup(t, false) // no vectors from the write: the loops have them to make
				e.store.Embedder = &duringEmbed{e.embedder, func(context.Context, []string) error {
					if lowered {
						sqlAsOwner(t, e, `UPDATE tenant_policies SET external_model_ceiling = 'public'`)
					}
					return nil
				}}
				if _, err := pass(e); err != nil {
					t.Fatal(err)
				}
				want := rows - 1
				if lowered {
					want = 0
				}
				if n := count(t, conn, `SELECT count(*) FROM knowledge_chunks WHERE embedding IS NOT NULL`); n != want {
					t.Errorf("%d chunks have a vector, want %d", n, want)
				}
			})
		}
	}
}

// A failure is held to the ceiling as well: a chunk that may not go to the embedder any more is not marked by an attempt made before.
func TestTheLoopsRecordNoChunkFailureAboveACeilingLoweredMeanwhile(t *testing.T) {
	for name, pass := range loops {
		for kind, failure := range map[string]error{"permanent": permanentErr{}, "transient": errors.New("busy")} {
			for _, lowered := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s, lowered: %v", name, kind, lowered), func(t *testing.T) {
					e := newEnv(t)
					retireSetup(e)
					e.must(200, "PUT", "/api/v1/policy", "alice", policyWithCeiling("internal"))
					e.store.Embedder = nil
					e.must(201, "POST", "/api/v1/knowledge/documents", "alice", kbDoc("handbook", "handbook://refused", "", "a text the embedder does not take"))
					e.store.Embedder = &duringEmbed{e.embedder, func(_ context.Context, texts []string) error {
						if strings.Join(texts, "") == embedding.ProbeText { // the endpoint works: it is the text
							return nil
						}
						if lowered {
							sqlAsOwner(t, e, `UPDATE tenant_policies SET external_model_ceiling = 'public'`)
						}
						return failure
					}}
					if _, err := pass(e); err != nil {
						t.Fatal(err)
					}
					marked := count(t, retireOwner(e, t), `SELECT count(*) FROM knowledge_chunks WHERE embed_error IS NOT NULL OR embed_attempts <> 0 OR embed_retry_at IS NOT NULL`)
					if lowered && marked != 0 || !lowered && marked != 1 {
						t.Errorf("%d chunks have a failure recorded (lowered: %v)", marked, lowered)
					}
				})
			}
		}
	}
}
