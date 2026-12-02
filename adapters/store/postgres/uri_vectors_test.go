package postgres

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"idp-cmi/internal/kbzip"
)

// A lone surrogate escape in the JSON: a high surrogate not followed by a low one, or a low one on its own.
var loneSurrogate = regexp.MustCompile(`\\u[dD][89abAB][0-9a-fA-F]{2}(?:\\u[dD][c-fC-F][0-9a-fA-F]{2})?|\\u[dD][c-fC-F][0-9a-fA-F]{2}`)

// The uri of an import entry is the one the Workspace makes for the same file of a folder upload: the shared vectors
// (tests/vectors/kb-uri-vectors.json, byte-identical to the Workspace's copy) give the uris, and the names both sides refuse. There are
// no exceptions.
func TestImportEntryURIsMatchTheWorkspaceVectors(t *testing.T) {
	raw, err := os.ReadFile("../../../tests/vectors/kb-uri-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			Name    string          `json:"name"`
			Path    json.RawMessage `json:"path"`
			URI     string          `json:"uri"`
			Refused bool            `json:"refused"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) < 55 {
		t.Fatalf("%d vectors", len(f.Vectors))
	}
	w := &ImportWorker{}
	for _, v := range f.Vectors {
		var path string
		if err := json.Unmarshal(v.Path, &path); err != nil {
			t.Fatal(err)
		}
		// A lone surrogate (JSON \ud800) cannot be a Go string: the decoder turns it into U+FFFD. In a zip entry it would be the three
		// bytes ED A0 80 (what a surrogate looks like when it is written out as UTF-8), which are not valid UTF-8 and are refused before
		// anything else is looked at. So the harness gives such a name those bytes in place of the U+FFFD, and the vector has to be refused.
		lone := false
		for _, m := range loneSurrogate.FindAllString(string(v.Path), -1) {
			lone = lone || len(m) == 6 // a pair is two escapes (12 characters) and is an ordinary character
		}
		if lone {
			if !v.Refused {
				t.Fatalf("%s: a lone surrogate that is not refused", v.Name)
			}
			path = strings.ReplaceAll(path, "�", "\xed\xa0\x80")
		}
		clean, err := kbzip.CleanPath(path)
		if v.Refused {
			if err == nil {
				t.Errorf("%s: refused by the Workspace and accepted as %q", v.Name, clean)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %q is refused: %v", v.Name, path, err)
			continue
		}
		if got := w.entryURI("me", "", clean); got != v.URI {
			t.Errorf("%s: %q gives %s, want %s", v.Name, path, got, v.URI)
		}
	}
}

// A job takes twice its archive from the memory budget (measured: a 250 MiB archive adds about 500 MiB to the heap) and a constant.
func TestAJobHoldsTwiceItsArchive(t *testing.T) {
	if got := jobHold(100 << 20); got != 2*(100<<20)+entryHold {
		t.Fatalf("%d", got)
	}
	if got := jobHold(1<<20) - jobHold(0); got != 2<<20 {
		t.Fatalf("%d", got)
	}
}

// An archive of the largest size takes no more than the default memory budget of a worker: the advertised limit can be reached.
func TestTheLargestArchiveFitsTheDefaultWorkerBudget(t *testing.T) {
	if ImportZipLimit != 128<<20 {
		t.Fatalf("the archive limit is %d", ImportZipLimit)
	}
	if need := jobHold(ImportZipLimit); need > DefaultImportMemory {
		t.Fatalf("a job for the largest archive needs %d, the default budget is %d", need, DefaultImportMemory)
	}
}
