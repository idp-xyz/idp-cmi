package kbzip

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
)

type member struct {
	name    string
	data    []byte
	mode    os.FileMode
	deflate bool
}

func build(t *testing.T, ms ...member) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, m := range ms {
		h := &zip.FileHeader{Name: m.name, Method: zip.Store}
		if m.deflate {
			h.Method = zip.Deflate
		}
		if m.mode != 0 {
			h.SetMode(m.mode)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(m.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func open(t *testing.T, data []byte) *Archive {
	t.Helper()
	a, err := Open(data, Limits{}, func(string) (int64, bool) { return 50 << 20, true })
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestEntryNames(t *testing.T) {
	good := map[string]string{"a.pdf": "a.pdf", "dir/sub/b.md": "dir/sub/b.md", "dir//c.txt": "dir/c.txt", "./d.txt": "d.txt", "Ünï/文档.pdf": "Ünï/文档.pdf"}
	for in, want := range good {
		got, err := CleanPath(in)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"../x.pdf", "a/../../x.pdf", "a/../x.pdf", "/etc/passwd.txt", `a\b.pdf`, `..\x.pdf`, `C:/x.pdf`, "a/\x00.pdf", "", "/", "a/./", "x/\n.pdf", "\xff.pdf"} {
		if got, err := CleanPath(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestEntriesAreClassified(t *testing.T) {
	data := build(t,
		member{name: "ok.pdf", data: []byte("%PDF-1.4 x")},
		member{name: "notes.md", data: []byte("# hi")},
		member{name: "../evil.pdf", data: []byte("x")},
		member{name: "/abs.pdf", data: []byte("x")},
		member{name: `back\slash.pdf`, data: []byte("x")},
		member{name: "inner.zip", data: []byte("PK\x03\x04")},
		member{name: "link.pdf", data: []byte("target"), mode: os.ModeSymlink | 0o777},
		member{name: "dev.pdf", data: []byte(""), mode: os.ModeDevice | 0o666},
		member{name: "\xff\xfe.pdf", data: []byte("x")},
		member{name: "a//dup.pdf", data: []byte("1")},
		member{name: "a/dup.pdf", data: []byte("2")},
		member{name: "run.exe", data: []byte("MZ")},
		member{name: "dir/", data: nil},
	)
	a := open(t, data)
	got := map[int]string{}
	for _, e := range a.Entries() {
		got[e.Index] = e.Err
	}
	wantErr := map[int]string{2: "..", 3: "absolute", 4: "backslash", 5: "archive", 6: "link", 7: "link", 8: "UTF-8", 10: "duplicate", 11: "not accepted"}
	for i := 0; i < 13; i++ {
		if w, bad := wantErr[i]; bad {
			if !strings.Contains(got[i], w) {
				t.Errorf("entry %d: error %q, want one mentioning %q", i, got[i], w)
			}
		} else if got[i] != "" {
			t.Errorf("entry %d: unexpected error %q", i, got[i])
		}
	}
	if len(a.Entries()) != 12 {
		t.Errorf("directories are skipped: %d entries", len(a.Entries()))
	}
}

func TestEntryLimits(t *testing.T) {
	var ms []member
	for i := 0; i < 1001; i++ {
		ms = append(ms, member{name: fmt.Sprintf("f%d.txt", i), data: []byte("x")})
	}
	if _, err := Open(build(t, ms...), Limits{}, func(string) (int64, bool) { return 1 << 20, true }); !errors.Is(err, ErrTooManyEntries) {
		t.Fatalf("1001 entries: %v", err)
	}
	if _, err := Open(build(t, ms[:1000]...), Limits{}, func(string) (int64, bool) { return 1 << 20, true }); err != nil {
		t.Fatalf("1000 entries: %v", err)
	}
	if _, err := Open([]byte("not a zip at all"), Limits{}, nil); !errors.Is(err, ErrNotZip) {
		t.Fatalf("not a zip: %v", err)
	}
	// the declared total is refused before anything is read
	big := build(t, member{name: "a.txt", data: make([]byte, 3<<20)}, member{name: "b.txt", data: make([]byte, 3<<20)})
	if _, err := Open(big, Limits{MaxTotal: 5 << 20}, func(string) (int64, bool) { return 50 << 20, true }); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("declared total: %v", err)
	}
	// a file above the limit of its type is refused as an entry
	a, err := Open(big, Limits{}, func(string) (int64, bool) { return 1 << 20, true })
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range a.Entries() {
		if !strings.Contains(e.Err, "larger") {
			t.Errorf("%s: %q", e.Path, e.Err)
		}
	}
}

func TestReadChecksTheRatioWhileReading(t *testing.T) {
	zeros := make([]byte, 60<<20) // more than the limit of the read: the ratio is what stops it, and early
	rng := rand.New(rand.NewSource(7))
	var prose bytes.Buffer
	for prose.Len() < 100000 {
		for i := 0; i < 3+rng.Intn(8); i++ {
			prose.WriteByte(byte('a' + rng.Intn(26)))
		}
		prose.WriteByte(' ')
	}
	a := open(t, build(t, member{name: "bomb.txt", data: zeros, deflate: true}, member{name: "fine.txt", data: prose.Bytes(), deflate: true}))
	es := a.Entries()
	if _, err := a.Read(es[0], 50<<20); !errors.Is(err, ErrRatio) {
		t.Fatalf("a bomb: %v", err)
	}
	if b, err := a.Read(es[1], 50<<20); err != nil || !bytes.Equal(b, prose.Bytes()) {
		t.Fatalf("an ordinary file: %d %v", len(b), err)
	}
}

// The header of the archive may lie about the size: what counts is what the stream yields.
func TestReadDoesNotTrustTheHeaders(t *testing.T) {
	data := build(t, member{name: "bomb.txt", data: make([]byte, 20<<20), deflate: true})
	i := bytes.Index(data, []byte("PK\x01\x02"))
	if i < 0 {
		t.Fatal("no central directory")
	}
	binary.LittleEndian.PutUint32(data[i+24:], 10) // the central directory says: 10 bytes
	a := open(t, data)
	es := a.Entries()
	if len(es) != 1 || es[0].Err != "" {
		t.Fatalf("the header's claim passes the classification: %+v", es)
	}
	if _, err := a.Read(es[0], 50<<20); err == nil || !(errors.Is(err, ErrRatio) || errors.Is(err, ErrTooLarge)) {
		t.Fatalf("a lying header: %v", err)
	}
}

func TestReadStopsAtTheSizeLimit(t *testing.T) {
	a := open(t, build(t, member{name: "a.txt", data: bytes.Repeat([]byte("abcdefghij"), 1000)}))
	if _, err := a.Read(a.Entries()[0], 5000); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("limit: %v", err)
	}
	if b, err := a.Read(a.Entries()[0], 10000); err != nil || len(b) != 10000 {
		t.Fatalf("exact: %d %v", len(b), err)
	}
}

func TestReadChecksTheCRC(t *testing.T) {
	data := build(t, member{name: "a.txt", data: []byte("hello world, this is the text")})
	i := bytes.Index(data, []byte("hello world"))
	data[i] ^= 0xff // a stored entry: the bytes changed after the CRC was written
	a := open(t, data)
	if _, err := a.Read(a.Entries()[0], 1<<20); err == nil {
		t.Fatal("a corrupt entry was accepted")
	}
}
