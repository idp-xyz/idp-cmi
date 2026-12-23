package integration

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-cmi/adapters/blob"
	"idp-cmi/adapters/store/postgres"
)

// ADR-0001 D97: whether an erasure waits for the object store is read from the database, so a process that saw it wait and one that
// did not say the same, and so do both when another process has finished it.
func TestTheWaitingErasuresAreTheSameInEveryProcess(t *testing.T) {
	ownerURL, serviceURL := scratchDB(t)
	e := newEnvOn(t, ownerURL, serviceURL)
	kbSources(e)
	other, err := postgres.Open(context.Background(), serviceURL) // the other process
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	st := &storeAway{Mem: &blob.Mem{}, err: blob.ErrUnavailable}
	e.store.Originals, other.Originals = st, st
	id := personalDoc(e, "bob", "x")
	if s, _, b := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", "bob", "application/pdf", []byte("%PDF x")); s != 200 {
		t.Fatalf("put %d %s", s, b)
	}
	st.down.Store(true)
	er := e.erased(map[string]any{"documentIds": []string{id}, "reason": "probe"})["erasureId"].(string)
	both := func(when string, want int) (oldest float64) {
		t.Helper()
		for who, s := range map[string]*postgres.Store{"the process that tried": e.store, "the other": other} {
			n, age := s.WaitingErasures(context.Background())
			if n != want || age < 0 || (want == 0 && age != 0) {
				t.Errorf("%s, %s: %d waiting, the oldest for %v s; want %d", when, who, n, age, want)
			}
			oldest = max(oldest, age)
		}
		return oldest
	}
	both("before anyone tried", 0)
	if _, err := e.store.PurgeAll(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	both("the store is away", 1)
	// the time counts from the first try, not from the last: move the first one back an hour and try again
	if _, err := pgxQuery(t, ownerURL, `UPDATE erasures SET domains = jsonb_set(domains, '{originals,waitingSince}', to_jsonb(now() - interval '1 hour')) RETURNING id::text`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.PurgeAll(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if age := both("tried again by the other", 1); age < 3590 || age > 3700 {
		t.Errorf("waiting for %v s, want an hour", age)
	}
	// the mark is the database's own: the interface shows what it showed
	if got := fmt.Sprint(e.must(200, "GET", "/api/v1/erasures/"+er, "alice", nil)); strings.Contains(got, "waitingSince") {
		t.Errorf("the interface shows the mark: %s", got)
	}
	st.down.Store(false)
	if _, err := other.PurgeAll(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if got := e.must(200, "GET", "/api/v1/erasures/"+er, "alice", nil); got["status"] != "verified" {
		t.Fatalf("after the store is back: %v", got)
	}
	both("finished by the other", 0)
}

// ADR-0001 D99: a database that answers and then holds the queries up (a table locked by a migration) does not hold the scrape up either: one
// deadline for all that a scrape asks. The database is there, and what it did not say has no value.
func TestAScrapeAnswersWhileTheTablesAreLocked(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner, err := pgx.Connect(ctx, e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE erasures, projection_events IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if up, ok := e.series("idp_cmi_db_up"); up != 1 || !ok {
		t.Errorf("idp_cmi_db_up is %v (exported: %v), want 1", up, ok)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the scrape took %v, want at most 3 s", took.Round(time.Millisecond))
	}
	for _, name := range []string{"idp_cmi_erasures_waiting_for_store", "idp_cmi_erasures_waiting_oldest_seconds", "idp_cmi_projection_pending", "idp_cmi_projection_oldest_age_seconds"} {
		if v, ok := e.series(name); ok {
			t.Errorf("%s is %v, but the database did not say", name, v)
		}
	}
}

// An erasure that failed for a reason of its own (the store refuses) does not wait for the store.
func TestAnErasureTheStoreRefusesIsNotWaiting(t *testing.T) {
	e := newEnv(t)
	kbSources(e)
	st := &storeAway{Mem: &blob.Mem{}, err: blob.ErrUnavailable}
	e.store.Originals = st
	id := personalDoc(e, "bob", "x")
	if s, _, b := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+id+"/original", "bob", "application/pdf", []byte("%PDF x")); s != 200 {
		t.Fatalf("put %d %s", s, b)
	}
	st.down.Store(true)
	e.erased(map[string]any{"documentIds": []string{id}, "reason": "probe"})
	_, _ = e.store.PurgeAll(context.Background(), 5)
	if n, _ := e.store.WaitingErasures(context.Background()); n != 1 {
		t.Fatalf("away: %d waiting", n)
	}
	st.err = &blob.StatusError{Op: "delete", Status: 403, Code: "AccessDenied"}
	_, _ = e.store.PurgeAll(context.Background(), 5)
	if n, age := e.store.WaitingErasures(context.Background()); n != 0 || age != 0 {
		t.Fatalf("refused: %d waiting for %v s", n, age)
	}
}
