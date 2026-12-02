package postgres

import (
	"encoding/json"
	"os"
	"testing"

	"idp-cmi/internal/kbzip"
)

// The uri of an import entry is the one the Workspace makes for the same file of a folder upload: the shared vectors
// (tests/vectors/kb-uri-vectors.json, byte-identical to the Workspace's copy) give the uris, and the names both sides refuse.
func TestImportEntryURIsMatchTheWorkspaceVectors(t *testing.T) {
	raw, err := os.ReadFile("../../../tests/vectors/kb-uri-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			Name    string `json:"name"`
			Path    string `json:"path"`
			URI     string `json:"uri"`
			Refused bool   `json:"refused"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) < 40 {
		t.Fatalf("%d vectors", len(f.Vectors))
	}
	w := &ImportWorker{}
	for _, v := range f.Vectors {
		clean, err := kbzip.CleanPath(v.Path)
		if v.Refused {
			if err == nil {
				t.Errorf("%s: %q is refused by the Workspace and was accepted as %q", v.Name, v.Path, clean)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %q is refused: %v", v.Name, v.Path, err)
			continue
		}
		if got := w.entryURI("me", "", clean); got != v.URI {
			t.Errorf("%s: %q gives %s, want %s", v.Name, v.Path, got, v.URI)
		}
	}
}
