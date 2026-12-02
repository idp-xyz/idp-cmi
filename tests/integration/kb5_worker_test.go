package integration

import (
	"context"
	"testing"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/kbzip"
)

// importer runs the import worker in process, as the service's own loop does.
type importer struct{ w *postgres.ImportWorker }

// newImporter makes a worker; after runs once an entry is recorded (the entries finished so far), and returns false to stop the job as a crash would.
func newImporter(e *env, limits kbzip.Limits, after func(importID string, done int) bool) *importer {
	w := &postgres.ImportWorker{Store: e.store, Owner: "it-import", Lease: time.Minute, Limits: limits}
	if after != nil {
		w.AfterEntry = after
	}
	return &importer{w: w}
}

// tick works one job; it reports how many it touched.
func (i *importer) tick(t *testing.T) int {
	t.Helper()
	n, err := i.w.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// runImports works the queue until it is empty.
func runImports(t *testing.T, e *env) {
	t.Helper()
	im := newImporter(e, kbzip.Limits{}, nil)
	for round := 0; round < 20; round++ {
		if im.tick(t) == 0 {
			return
		}
	}
	t.Fatal("the import queue did not drain")
}
