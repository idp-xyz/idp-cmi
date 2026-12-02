package kbzip

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand"
	"os"
	"runtime"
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
	good := map[string]string{"a.pdf": "a.pdf", "dir/sub/b.md": "dir/sub/b.md", "Ünï/文档.pdf": "Ünï/文档.pdf"}
	for in, want := range good {
		got, err := CleanPath(in)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"../x.pdf", "a/../../x.pdf", "a/../x.pdf", "/etc/passwd.txt", `a\b.pdf`, `..\x.pdf`, `C:/x.pdf`, "a/\x00.pdf", "", "/", "a/./", "x/\n.pdf", "\xff.pdf", "dir//c.txt", "./d.txt", "a/./b.txt"} {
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
	wantErr := map[int]string{2: "..", 3: "absolute", 4: "backslash", 5: "archive", 6: "link", 7: "link", 8: "UTF-8", 9: "empty", 11: "not accepted"}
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

// raw archives, for what the writer of the standard library will not make

func le16(b []byte, v uint16) { binary.LittleEndian.PutUint16(b, v) }
func le32(b []byte, v uint32) { binary.LittleEndian.PutUint32(b, v) }
func le64(b []byte, v uint64) { binary.LittleEndian.PutUint64(b, v) }

// cdRecord is a central directory record of a stored or deflated entry whose local header is at off.
func cdRecord(name string, method uint16, crc uint32, comp, uncomp uint32, off uint32) []byte {
	r := make([]byte, 46+len(name))
	le32(r[0:], 0x02014b50)
	le16(r[4:], 20)
	le16(r[6:], 20)
	le16(r[10:], method)
	le32(r[16:], crc)
	le32(r[20:], comp)
	le32(r[24:], uncomp)
	le16(r[28:], uint16(len(name)))
	le32(r[42:], off)
	copy(r[46:], name)
	return r
}

func localHeader(name string, method uint16, crc uint32, comp, uncomp uint32) []byte {
	r := make([]byte, 30+len(name))
	le32(r[0:], 0x04034b50)
	le16(r[4:], 20)
	le16(r[8:], method)
	le32(r[14:], crc)
	le32(r[18:], comp)
	le32(r[22:], uncomp)
	le16(r[26:], uint16(len(name)))
	copy(r[30:], name)
	return r
}

func eocd(count int, cdSize, cdOff int, zip64 bool) []byte {
	var b []byte
	c16 := uint16(count)
	if zip64 {
		rec := make([]byte, 56)
		le32(rec[0:], 0x06064b50)
		le64(rec[4:], 44)
		le16(rec[12:], 45)
		le16(rec[14:], 45)
		le64(rec[24:], uint64(count))
		le64(rec[32:], uint64(count))
		le64(rec[40:], uint64(cdSize))
		le64(rec[48:], uint64(cdOff))
		loc := make([]byte, 20)
		le32(loc[0:], 0x07064b50)
		le64(loc[8:], uint64(cdOff+cdSize))
		le32(loc[16:], 1)
		b = append(b, rec...)
		b = append(b, loc...)
		c16 = 0xffff
	}
	e := make([]byte, 22)
	le32(e[0:], 0x06054b50)
	le16(e[8:], c16)
	le16(e[10:], c16)
	if zip64 {
		le32(e[12:], 0xffffffff)
		le32(e[16:], 0xffffffff)
	} else {
		le32(e[12:], uint32(cdSize))
		le32(e[16:], uint32(cdOff))
	}
	return append(b, e...)
}

// emptyRecords is the central directory of n empty records, after one local header.
func emptyRecords(n int, zip64 bool) []byte {
	out := localHeader("", 0, 0, 0, 0)
	start := len(out)
	cd := cdRecord("", 0, 0, 0, 0, 0)
	for i := 0; i < n; i++ {
		out = append(out, cd...)
	}
	return append(out, eocd(n, len(out)-start, start, zip64)...)
}

func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// The central directory is looked at before the standard reader parses it: an archive of millions of empty records is refused on
// its end record, not after the records are in memory.
func TestTheDirectoryIsBoundedBeforeItIsParsed(t *testing.T) {
	small := func(string) (int64, bool) { return 50 << 20, true }
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"60000 records":                                         {emptyRecords(60000, false), ErrTooManyEntries},
		"zip64 with 5 million records":                          {emptyRecords(5_000_000, true), ErrTooManyEntries},
		"a directory that is too large":                         {append(append(localHeader("", 0, 0, 0, 0), make([]byte, 40<<20)...), eocd(10, 40<<20, 30, false)...), ErrDirectory},
		"a directory outside the file":                          {append(localHeader("", 0, 0, 0, 0), eocd(10, 460, 1<<20, false)...), ErrDirectory},
		"a directory that runs past the file":                   {append(localHeader("", 0, 0, 0, 0), eocd(10, 1<<20, 30, false)...), ErrDirectory},
		"zip64, a directory that is too large":                  {append(append(localHeader("", 0, 0, 0, 0), make([]byte, 40<<20)...), eocd(10, 40<<20, 30, true)...), ErrDirectory},
		"1000 entries whose names make the directory too large": {bigNames(), ErrDirectory},
		"no end record":                                         {make([]byte, 5000), ErrNotZip},
	} {
		var err error
		alloc := allocated(func() { _, err = Open(tc.data, Limits{}, small) })
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
		if alloc > 4<<20 {
			t.Errorf("%s: %d bytes allocated to refuse it", name, alloc>>10)
		}
	}
	// the bound is stated: 1000 entries of at most 46 + 1024 + 1024 + 1024 bytes
	if MaxDirectoryBytes != 1000*(46+3*1024) {
		t.Errorf("the bound is %d", MaxDirectoryBytes)
	}
	// a legitimate archive still opens
	if _, err := Open(build(t, member{name: "a.txt", data: []byte("x")}), Limits{}, small); err != nil {
		t.Fatal(err)
	}
}

// Entries whose data overlap are the way round the total: 200 records over one local header, stored or deflated.
func TestOverlappingEntriesAreRefused(t *testing.T) {
	small := func(string) (int64, bool) { return 50 << 20, true }
	data := bytes.Repeat([]byte("0123456789"), 10000)
	stored := localHeader("x", 0, crc32.ChecksumIEEE(data), uint32(len(data)), uint32(len(data)))
	stored = append(stored, data...)
	var fb bytes.Buffer
	fw, _ := flate.NewWriter(&fb, flate.BestCompression)
	zeros := make([]byte, 20<<20)
	_, _ = fw.Write(zeros)
	_ = fw.Close()
	deflated := localHeader("x", 8, crc32.ChecksumIEEE(zeros), uint32(fb.Len()), uint32(len(zeros)))
	deflated = append(deflated, fb.Bytes()...)
	for name, tc := range map[string]struct {
		local        []byte
		method       uint16
		crc          uint32
		comp, uncomp uint32
	}{
		"stored":  {stored, 0, crc32.ChecksumIEEE(data), uint32(len(data)), uint32(len(data))},
		"deflate": {deflated, 8, crc32.ChecksumIEEE(zeros), uint32(fb.Len()), uint32(len(zeros))},
	} {
		out := append([]byte(nil), tc.local...)
		start := len(out)
		for i := 0; i < 200; i++ {
			out = append(out, cdRecord(fmt.Sprintf("f%d.txt", i), tc.method, tc.crc, tc.comp, tc.uncomp, 0)...)
		}
		out = append(out, eocd(200, len(out)-start, start, false)...)
		if _, err := Open(out, Limits{}, small); !errors.Is(err, ErrOverlap) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// two entries that follow each other do not overlap
	if _, err := Open(build(t, member{name: "a.txt", data: []byte("aaaa")}, member{name: "b.txt", data: []byte("bbbb")}), Limits{}, small); err != nil {
		t.Fatal(err)
	}
	// an entry whose data run into the directory are outside the file's data
	out := localHeader("x", 0, 0, 1000, 1000)
	out = append(out, make([]byte, 10)...)
	start := len(out)
	out = append(out, cdRecord("x.txt", 0, 0, 1000, 1000, 0)...)
	out = append(out, eocd(1, len(out)-start, start, false)...)
	if _, err := Open(out, Limits{}, small); !errors.Is(err, ErrOverlap) {
		t.Errorf("data beyond the file: %v", err)
	}
}

// What a failed read yielded counts against the total as well.
func TestEveryByteTheReaderEmitsIsCounted(t *testing.T) {
	a := open(t, build(t, member{name: "bomb.txt", data: make([]byte, 8<<20), deflate: true}, member{name: "ok.txt", data: []byte("fine")}))
	es := a.Entries()
	_, emitted, err := a.ReadN(es[0], 50<<20)
	if !errors.Is(err, ErrRatio) || emitted == 0 {
		t.Fatalf("%d %v", emitted, err)
	}
	_, e2, err := a.ReadN(es[1], 50<<20)
	if err != nil || e2 != 4 || a.Emitted() != emitted+4 {
		t.Fatalf("%d %v total %d", e2, err, a.Emitted())
	}
}

func TestStricterNames(t *testing.T) {
	for _, bad := range []string{"a\u0085b.md", "a\u202eb.md", "a\u200db.md", "a\u2028b.md", "\ufeffa.md", "a\u00adb.md"} {
		if got, err := CleanPath(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
	if got, err := CleanPath("é/café.md"); err != nil || got != "é/café.md" {
		t.Errorf("a name is normalized to NFC: %q %v", got, err)
	}
	a := open(t, build(t, member{name: "é.md", data: []byte("1")}, member{name: "é.md", data: []byte("2")}, member{name: "Readme.md", data: []byte("3")}, member{name: "README.md", data: []byte("4")}))
	es := a.Entries()
	if es[0].Err != "" || !strings.Contains(es[1].Err, "duplicate") || es[2].Err != "" || !strings.Contains(es[3].Err, "duplicate") {
		t.Errorf("normalization twins and case twins: %q %q %q %q", es[0].Err, es[1].Err, es[2].Err, es[3].Err)
	}
}

// The end record may lie: the standard reader goes on parsing headers from the start of the directory until one fails, whatever the end
// record says, so the directory is walked here, by the count and the size that were checked, and has to end exactly at the end record.
func TestALyingEndRecordCostsNothing(t *testing.T) {
	small := func(string) (int64, bool) { return 50 << 20, true }
	records := 200000 // 9 MB of empty headers; the review's probe had 5.8 million (KB5_MEASURE=1 uses that)
	if os.Getenv("KB5_MEASURE") != "" {
		records = 5_800_000
	}
	build := func(count, size int, zip64 bool) []byte {
		out := localHeader("", 0, 0, 0, 0)
		start := len(out)
		cd := cdRecord("", 0, 0, 0, 0, 0)
		for i := 0; i < records; i++ {
			out = append(out, cd...)
		}
		return append(out, eocd(count, size, start, zip64)...)
	}
	for name, data := range map[string][]byte{
		"count 1, size 46":           build(1, 46, false),
		"count 0, size 0":            build(0, 0, false),
		"zip64, count 1, size 46":    build(1, 46, true),
		"zip64, count 0, size 0":     build(0, 0, true),
		"the true count and size":    build(records, records*46, false),
		"size 0xffff (Go's trigger)": build(1, 0xffff, false),
	} {
		var err error
		alloc := allocated(func() { _, err = Open(data, Limits{}, small) })
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		t.Logf("%s: %d records, %d KiB allocated", name, records, alloc>>10)
		if alloc > 8<<20 {
			t.Errorf("%s: %d MiB allocated to refuse it", name, alloc>>20)
		}
	}
	// the directory holds more than the entries counted
	two := build2(t)
	if _, err := Open(two.more, Limits{}, small); !errors.Is(err, ErrDirectory) {
		t.Errorf("more headers than counted: %v", err)
	}
	if a, err := Open(two.honest, Limits{}, small); err != nil || len(a.Entries()) != 2 {
		t.Errorf("an honest archive: %v", err)
	}
}

type twoEntries struct{ honest, more []byte }

// build2 is an archive of two entries, and the same with an end record that counts one and says the size of one.
func build2(t *testing.T) twoEntries {
	t.Helper()
	honest := build(t, member{name: "a.txt", data: []byte("aaaa")}, member{name: "b.txt", data: []byte("bbbb")})
	i := bytes.LastIndex(honest, []byte("PK\x05\x06"))
	more := append([]byte(nil), honest...)
	binary.LittleEndian.PutUint16(more[i+8:], 1)
	binary.LittleEndian.PutUint16(more[i+10:], 1) // one counted, but the directory is the size of two
	return twoEntries{honest, more}
}

// An archive with data in front of it (a self-extracting one) is read as the standard reader reads it: the offsets are relative to where
// the archive begins.
func TestAnArchiveWithDataInFrontOfItStillOpens(t *testing.T) {
	small := func(string) (int64, bool) { return 50 << 20, true }
	honest := build(t, member{name: "a.txt", data: []byte("hello")}, member{name: "dir/b.txt", data: bytes.Repeat([]byte("xy"), 500), deflate: true})
	for name, prefix := range map[string][]byte{"a stub": bytes.Repeat([]byte("MZ stub "), 130), "nothing": nil, "one byte": {0}} {
		a, err := Open(append(append([]byte(nil), prefix...), honest...), Limits{}, small)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		es := a.Entries()
		if len(es) != 2 {
			t.Fatalf("%s: %d entries", name, len(es))
		}
		if b, err := a.Read(es[0], 1<<20); err != nil || string(b) != "hello" {
			t.Fatalf("%s: %q %v", name, b, err)
		}
		if b, err := a.Read(es[1], 1<<20); err != nil || len(b) != 1000 {
			t.Fatalf("%s: %d %v", name, len(b), err)
		}
	}
	// and the ZIP64 form of an honest archive: a directory that is found through the locator
	z := localHeader("a.txt", 0, crc32.ChecksumIEEE([]byte("hello")), 5, 5)
	z = append(z, "hello"...)
	start := len(z)
	z = append(z, cdRecord("a.txt", 0, crc32.ChecksumIEEE([]byte("hello")), 5, 5, 0)...)
	z = append(z, eocd(1, len(z)-start, start, true)...)
	a, err := Open(z, Limits{}, small)
	if err != nil || len(a.Entries()) != 1 {
		t.Fatalf("zip64: %v", err)
	}
	if b, err := a.Read(a.Entries()[0], 1<<20); err != nil || string(b) != "hello" {
		t.Fatalf("zip64 read: %q %v", b, err)
	}
}

func TestDriveLettersLongPathsAndSurrogatesAreRefused(t *testing.T) {
	for _, bad := range []string{"C:/x.pdf", "c:y.pdf", "Z:", strings.Repeat("a", 1025) + ".pdf", "a/" + strings.Repeat("b/", 600) + "c.pdf", "a\xed\xa0\x80b.pdf"} {
		if got, err := CleanPath(bad); err == nil {
			t.Errorf("%q accepted as %q", bad[:min(len(bad), 20)], got)
		}
	}
	if got, err := CleanPath("ab:c$d.pdf"); err != nil || got != "ab:c$d.pdf" {
		t.Errorf("a colon after the first character is a character: %q %v", got, err)
	}
}

// bigNames is an honest-looking archive of 1000 entries whose names are 4000 bytes each: more than the directory bound allows.
func bigNames() []byte {
	out := localHeader("", 0, 0, 0, 0)
	start := len(out)
	for i := 0; i < 1000; i++ {
		out = append(out, cdRecord(strings.Repeat("a", 4000), 0, 0, 0, 0, 0)...)
	}
	return append(out, eocd(1000, len(out)-start, start, false)...)
}
