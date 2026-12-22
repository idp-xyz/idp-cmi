package main

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// The service runs in one of three forms (ADR-0001 D60, D97): serve is the API and the background work in one process; api is the API
// alone; worker is the background work alone. This file is the one place that says which form starts and wires what. run (main.go) asks
// it before every part, so a part that is not in a form's row is not started there.

// part is one thing a form starts (a listener, a loop) or wires (what a request or a loop needs of the configuration, without a loop).
type part string

// What is started.
const (
	partAPI           part = "api"                          // the public HTTP API (IDP_CMI_LISTEN)
	partQueryProbe    part = "query-endpoint-probe"         // D59: resolving reads its state in memory, so it runs where resolving does
	partGate          part = "originals-gate"               // the only thing that marks the object store reachable for this process
	partSweep         part = "expiry-sweep"                 // expiry, and withdrawing versions that waited too long (D95)
	partConversion    part = "conversion-and-file-endpoint" // the conversion worker, its ticket purge, and the ingest sandbox's file endpoint (D61 to D70)
	partImport        part = "archive-import"               // the import worker and its sweep (D81)
	partProjection    part = "projection-and-backfill"      // the two embedding loops (D26, D79)
	partConsolidation part = "consolidation-timer"          // D15; the manual consolidation needs only the wiring
	partConnectors    part = "connectors-and-erasure-purge" // D16, D20: one ticker; the manual sync needs only the wiring
)

// What is wired.
const (
	wireVerifier   part = "token-verifier"
	wireConversion part = "conversion-settings" // an upload queues a conversion only where this is set
	wireDocuments  part = "document-embedder"   // the vector of a memory write; projection and backfill
	wireQueries    part = "query-embedder"
	wireConsolid   part = "consolidator"
	wireIngester   part = "ingester"
)

// runForm is one row of the table.
type runForm struct {
	name   string
	starts []part
	wires  []part
	// needsMetrics: the metrics listener carries the form's probes (/healthz, /readyz), so it has to be there.
	needsMetrics bool
}

var (
	background = []part{partSweep, partConversion, partImport, partProjection, partConsolidation, partConnectors}

	formAPI = runForm{name: "api",
		starts: []part{partAPI, partQueryProbe, partGate},
		wires:  []part{wireVerifier, wireConversion, wireDocuments, wireQueries, wireConsolid, wireIngester}}
	formWorker = runForm{name: "worker", needsMetrics: true,
		starts: append([]part{partGate}, background...),
		wires:  []part{wireConversion, wireDocuments, wireConsolid, wireIngester}}
	formServe = runForm{name: "serve",
		starts: append([]part{partAPI, partQueryProbe, partGate}, background...),
		wires:  formAPI.wires}

	runForms = map[string]runForm{formServe.name: formServe, formAPI.name: formAPI, formWorker.name: formWorker}
)

// has says whether the form starts or wires p.
func (f runForm) has(p part) bool { return slices.Contains(f.starts, p) || slices.Contains(f.wires, p) }

// launcher starts the parts of a form and remembers what it started and wired, for the start-up log line.
type launcher struct {
	form    runForm
	started []part
	wired   []part
	loops   sync.WaitGroup
}

// loop runs fn in a goroutine if the form has the part.
func (l *launcher) loop(p part, fn func()) {
	if !l.form.has(p) {
		return
	}
	l.started = append(l.started, p)
	l.loops.Go(fn)
}

// wire runs fn, which sets fields, if the form has the part.
func (l *launcher) wire(p part, fn func()) {
	if !l.form.has(p) {
		return
	}
	l.wired = append(l.wired, p)
	fn()
}

// wait gives the loops up to d to end after their context has.
func (l *launcher) wait(d time.Duration) bool {
	done := make(chan struct{})
	go func() { l.loops.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// report logs the form, what it started and wired, and what it would have started or wired but the configuration has off.
func (l *launcher) report(log *slog.Logger) {
	var off []part
	for _, p := range append(slices.Clone(l.form.starts), l.form.wires...) {
		if !slices.Contains(l.started, p) && !slices.Contains(l.wired, p) {
			off = append(off, p)
		}
	}
	log.Info("run form", "form", l.form.name, "started", join(l.started), "wired", join(l.wired), "notConfigured", join(off))
}

func join(ps []part) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = string(p)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}
