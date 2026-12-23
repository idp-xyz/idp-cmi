package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"testing"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/config"
	"idp-cmi/internal/observability"
)

// ADR-0001 D97: what each form starts and wires, said a second time here, so that a change of the table is a change of this test too.
// serve is what the service started before there were forms.
func TestWhatEachFormStartsAndWires(t *testing.T) {
	want := map[string]struct{ starts, wires []part }{
		"serve": {
			[]part{"api", "query-endpoint-probe", "originals-gate", "expiry-sweep", "conversion-and-file-endpoint", "archive-import", "projection-and-backfill", "consolidation-timer", "connectors-and-erasure-purge"},
			[]part{"token-verifier", "conversion-settings", "document-embedder", "query-embedder", "consolidator", "ingester"}},
		"api": {
			[]part{"api", "query-endpoint-probe", "originals-gate"},
			[]part{"token-verifier", "conversion-settings", "document-embedder", "query-embedder", "consolidator", "ingester"}},
		"worker": {
			[]part{"originals-gate", "expiry-sweep", "conversion-and-file-endpoint", "archive-import", "projection-and-backfill", "consolidation-timer", "connectors-and-erasure-purge"},
			[]part{"conversion-settings", "document-embedder", "consolidator", "ingester"}},
	}
	if len(runForms) != len(want) {
		t.Fatalf("%d forms, want %d", len(runForms), len(want))
	}
	for name, w := range want {
		f := runForms[name]
		if f.name != name || join(f.starts) != join(w.starts) || join(f.wires) != join(w.wires) {
			t.Errorf("%s starts %s and wires %s", name, join(f.starts), join(f.wires))
		}
		if f.needsMetrics != (name == "worker") {
			t.Errorf("%s: needsMetrics %v", name, f.needsMetrics)
		}
	}
	// S1 of the design: apart from the gate, which both need, no part is in both halves, and serve is the two together
	for _, p := range formServe.starts {
		a, w := slices.Contains(formAPI.starts, p), slices.Contains(formWorker.starts, p)
		if !a && !w || a && w && p != partGate {
			t.Errorf("%s: in api %v, in worker %v", p, a, w)
		}
	}
}

func TestTheLauncherStartsOnlyWhatTheFormHas(t *testing.T) {
	var buf bytes.Buffer
	l := &launcher{form: formAPI}
	ran := make(chan part, 4)
	l.loop(partGate, func() { ran <- partGate })
	l.loop(partSweep, func() { ran <- partSweep })
	l.wire(wireIngester, func() { ran <- wireIngester })
	if !l.wait(5 * time.Second) {
		t.Fatal("the loop did not end")
	}
	close(ran)
	for p := range ran {
		if p == partSweep {
			t.Error("the sweep ran in the api form")
		}
	}
	l.report(slog.New(slog.NewJSONHandler(&buf, nil)))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line["form"] != "api" || line["started"] != "originals-gate" || line["wired"] != "ingester" ||
		line["notConfigured"] != "api,consolidator,conversion-settings,document-embedder,query-embedder,query-endpoint-probe,token-verifier" {
		t.Fatalf("%v", line)
	}
}

// What the configuration says about embedding reaches the store.
func TestTheStoreGetsTheSettingsOfTheEmbedding(t *testing.T) {
	store := &postgres.Store{}
	if _, err := wireEmbedding(slog.New(slog.DiscardHandler), &launcher{form: formAPI}, store, observability.NewMetrics(), &config.Embedding{BaseURL: "http://127.0.0.1:9/v1", Model: "m",
		MaxMemoryTokens: 900, WriteTimeout: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if store.Embedder == nil || store.MaxMemoryTokens != 900 || store.WriteEmbedTimeout != 3*time.Second {
		t.Errorf("embedder %v, %d tokens, a write waits %v", store.Embedder, store.MaxMemoryTokens, store.WriteEmbedTimeout)
	}
}
