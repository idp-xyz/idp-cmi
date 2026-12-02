package api

import (
	"bytes"
	"io"
	"runtime"
	"testing"
)

// An archive is read into one buffer of the size the request announced, not into one that grows by doubling (which holds two or three
// copies of 256 MiB at its peak).
func TestAnArchiveIsReadIntoOneBufferOfItsSize(t *testing.T) {
	const size = 40 << 20
	src := bytes.NewReader(make([]byte, size))
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	got, err := readExact(src, size, 256<<20)
	runtime.ReadMemStats(&b)
	if err != nil || len(got) != size {
		t.Fatalf("%d %v", len(got), err)
	}
	if alloc := b.TotalAlloc - a.TotalAlloc; alloc > size+size/10 {
		t.Fatalf("%d MiB allocated to read %d MiB", alloc>>20, size>>20)
	}
	// a body of unknown length is read in segments and joined: twice its size at most
	got, err = readExact(io.NopCloser(bytes.NewReader(make([]byte, 9<<20))), -1, 256<<20)
	if err != nil || len(got) != 9<<20 {
		t.Fatalf("%d %v", len(got), err)
	}
	if _, err := readExact(bytes.NewReader(make([]byte, 2<<20)), -1, 1<<20); err == nil {
		t.Fatal("more than the limit")
	}
	if _, err := readExact(bytes.NewReader(nil), 300<<20, 256<<20); err == nil {
		t.Fatal("an announced length above the limit")
	}
}

// One tenant may hold at most half of the import gate: the other tenant can still import.
func TestATenantHoldsAtMostHalfTheImportGate(t *testing.T) {
	var g tenantByteGate
	const max = 10000
	relA, ok := g.acquire("a", 5000, max)
	if !ok {
		t.Fatal("half of the gate")
	}
	if _, ok := g.acquire("a", 1, max); ok {
		t.Fatal("more than half for one tenant")
	}
	relB, ok := g.acquire("b", 5000, max)
	if !ok {
		t.Fatal("another tenant is not held back by the first")
	}
	if _, ok := g.acquire("b", 1, max); ok {
		t.Fatal("the gate is full")
	}
	relA()
	relB()
	if _, ok := g.acquire("a", 5000, max); !ok {
		t.Fatal("released")
	}
}
