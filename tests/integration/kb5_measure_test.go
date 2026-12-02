package integration

import (
	"context"
	"crypto/rand"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/kbzip"
)

// sink is an object store that keeps only the import archive (as the object store outside the process would), so that what is measured
// is what the process holds, not what the test keeps.
type sink struct {
	mu   sync.Mutex
	keep map[string][]byte
}

func (s *sink) Put(_ context.Context, k string, d []byte) error {
	if strings.HasPrefix(k, "kb-import/") {
		s.mu.Lock()
		s.keep[k] = append([]byte(nil), d...)
		s.mu.Unlock()
	}
	return nil
}
func (s *sink) Get(_ context.Context, k string, max int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.keep[k]...), nil
}
func (s *sink) Delete(_ context.Context, k string) error {
	s.mu.Lock()
	delete(s.keep, k)
	s.mu.Unlock()
	return nil
}
func (s *sink) ListKeys(_ context.Context, p string) ([]string, error) { return nil, nil }

// TestMeasureImportPeakHeap measures the heap the import worker holds for a legitimate archive of about 256 MiB (five incompressible
// PDF files of 50 MiB). Run with KB5_MEASURE=1; the figures are in ADR-0001 D81 (the review of KB5) and give the GOMEMLIMIT to set.
// (This file keeps the name of the scratch test it began as.)
func TestMeasureImportPeakHeap(t *testing.T) {
	if testing.Short() || strings.TrimSpace(fmt.Sprint(envMeasure())) == "" {
		t.Skip("KB5_MEASURE is not set")
	}
	c := newConv(t)
	c.e.host.MaxImportBytesInFlight = 700 << 20 // one tenant may hold half of the gate
	st := &sink{keep: map[string][]byte{}}
	c.e.store.Originals = st
	var ms []zmember
	for i := 0; i < 5; i++ {
		b := make([]byte, 50<<20-64)
		_, _ = rand.Read(b)
		ms = append(ms, zmember{name: fmt.Sprintf("big%d.pdf", i), data: append([]byte("%PDF-1.4 "), b...)})
	}
	archive := zipOf(t, ms...)
	size := len(archive)
	ms = nil
	if code, id, out := startImport(c.e, "bob", "knowledgeBase=me", archive); code != 202 {
		t.Fatalf("%d %s %v", code, id, out)
	}
	archive = nil
	if lim := osGetenv("KB5_MEMLIMIT_MIB"); lim != "" {
		var n int64
		_, _ = fmt.Sscan(lim, &n)
		debug.SetMemoryLimit(n << 20)
	}
	debug.FreeOSMemory()
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak {
				peak = m.HeapInuse
			}
			time.Sleep(3 * time.Millisecond)
		}
	}()
	im := newImporter(c.e, kbzip.Limits{}, nil)
	im.w.Budget = postgres.NewByteBudget(700 << 20) // a job of 250 MiB takes 2 x 250 + 100
	im.tick(t)
	close(stop)
	<-done
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	t.Logf("archive %d MiB; heap before the job %d MiB (the stored copy of the archive is %d MiB of it, which an object store outside the process would not be); peak heap in use %d MiB; the job added %d MiB; Sys %d MiB",
		size>>20, base.HeapInuse>>20, size>>20, peak>>20, (peak-base.HeapInuse)>>20, after.Sys>>20)
	_, imp := getImport(c.e, "bob", firstImportID(t, c))
	t.Logf("imports: %v", imp["counts"])
}

func envMeasure() string { return osGetenv("KB5_MEASURE") }

func firstImportID(t *testing.T, c *conv) string {
	var id string
	if err := ownerQuery(t, c.e.ownerURL, `SELECT id::text FROM knowledge_imports ORDER BY created_at LIMIT 1`, &id); err != nil {
		t.Fatal(err)
	}
	return id
}
