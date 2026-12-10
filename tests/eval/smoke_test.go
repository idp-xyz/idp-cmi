package eval

// CI smoke guard of the evaluations (ADR-0001 D94). The memory, large and LongMemEval measurements only run their hybrid configuration
// against a real embedding endpoint (IDP_EVAL_EMBEDDING_URL), which CI does not have, so a change in how rows get their vectors could make
// "hybrid" measure lexical retrieval again without anyone seeing it (it happened once: after D93 the backfill left every new row to the
// projection, the memory test ran none, no vector was stored, and the hybrid numbers equalled the lexical ones until 1210a48 switched the
// grace off). These tests use the same seeding and vectorizing code as the real ones with a deterministic double (embedding.Fake), and
// assert that the vectors are there and that the hybrid configuration finds with them what the lexical one cannot.

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/authorization"
	"idp-cmi/internal/cmi"
	cmictx "idp-cmi/internal/context"
	"idp-cmi/internal/embedding"
)

var smokeNow = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

// TestSmokeMemoryVectorsAreStored seeds the whole memory dataset as TestMemoryDialogues does and requires a vector of the embedder's model on every row.
func TestSmokeMemoryVectorsAreStored(t *testing.T) {
	raw, err := os.ReadFile("dataset_memory.json")
	if err != nil {
		t.Skip("no dataset_memory.json (python3 tests/eval/gen_memory.py)")
	}
	var ds memoryDataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatal(err)
	}
	store, tenant, _ := scratch(t)
	store.Now = func() time.Time { return smokeNow }
	seedMemory(t, store, tenant, ds, nil, func(day int) time.Time { return smokeNow.Add(-time.Duration(ds.Today-day) * 24 * time.Hour) })
	n := embedStored(t, store, &embedding.Fake{Dims: 128}) // fails unless every row holds a vector
	t.Logf("%d memory rows hold a vector", n)
}

// TestSmokeLargeVectorsAreStored does the same for the large set (documents and memory), which attaches the embedder before seeding.
func TestSmokeLargeVectorsAreStored(t *testing.T) {
	raw, err := os.ReadFile("dataset_large.json")
	if err != nil {
		t.Skip("no dataset_large.json")
	}
	var ds dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatal(err)
	}
	store, tenant, owner := scratch(t)
	store.Now = func() time.Time { return smokeNow }
	store.Embedder = &embedding.Fake{Dims: 128, Synonyms: ds.Synonyms}
	seed(t, ds, store, tenant, owner, smokeNow)
	requireVectors(t, store)
	t.Logf("%d rows hold a vector", embedStored(t, store, store.Embedder))
}

// TestSmokeHybridFindsWhatLexicalCannot: the fixture holds one record that answers "puppy name" only by meaning (the double maps puppy
// to dog); lexical retrieval must return nothing, the hybrid configuration, built as TestMemoryDialogues builds it, must return the record.
func TestSmokeHybridFindsWhatLexicalCannot(t *testing.T) {
	var ds memoryDataset
	ds.Today = 10
	persona := struct {
		ID  string `json:"id"`
		Raw []struct {
			Ref     string `json:"ref"`
			Day     int    `json:"day"`
			Content string `json:"content"`
		} `json:"raw"`
		Facts     []memFact `json:"facts"`
		Questions []struct {
			ID, Kind, Lang, Slot, Text, Value string
			CurrentRaw, CurrentFact           string
			StaleRaw, StaleFacts              []string
			StaleValues                       []string `json:"staleValues"`
		} `json:"questions"`
	}{ID: "smoke"}
	for i, c := range []string{"my dog is called Rex", "green tea is my favourite drink"} {
		persona.Raw = append(persona.Raw, struct {
			Ref     string `json:"ref"`
			Day     int    `json:"day"`
			Content string `json:"content"`
		}{Ref: "smoke-" + string(rune('a'+i)), Day: 5 + i, Content: c})
	}
	ds.Personas = append(ds.Personas, persona)
	store, tenant, _ := scratch(t)
	store.Now = func() time.Time { return smokeNow }
	seedMemory(t, store, tenant, ds, nil, func(day int) time.Time { return smokeNow.Add(-time.Duration(ds.Today-day) * 24 * time.Hour) })
	fake := &embedding.Fake{Dims: 128, Synonyms: map[string]string{"puppy": "dog"}}
	if n := embedStored(t, store, fake); n != 2 {
		t.Fatalf("%d vectors stored, want 2", n)
	}
	ask := func(emb embedding.Embedder) []string {
		resolver := &cmictx.Resolver{Store: store, Embedder: emb, Now: func() time.Time { return smokeNow }, SemanticFloor: 0.40, MemoryFloor: 0.20, Blend: 0.05}
		v := postgres.Visibility{Subject: "smoke-raw", Roles: []string{authorization.RoleReader}, Ceiling: cmi.SensitivityInternal}
		pkg, _, err := resolver.Resolve(context.Background(), tenant, v, cmictx.Request{Query: "puppy name", Purpose: "evaluation", Budget: &cmi.Budget{MaxItems: 5, MaxTokens: 8000}})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, it := range pkg.Items {
			got = append(got, it.Excerpt)
		}
		return got
	}
	if got := ask(nil); len(got) != 0 {
		t.Fatalf("lexical retrieval returned %q; the fixture must be reachable only through the vector", got)
	}
	got := ask(fake)
	if len(got) == 0 || !mentions(got[0], "Rex") {
		t.Fatalf("hybrid retrieval did not find the record through its vector: %q", got)
	}
}
