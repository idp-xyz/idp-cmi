// Package kbzip reads the archive of a knowledge import (ADR-0001 D81): it lists the entries and says, before anything is read,
// which of them are refused and why; it reads one entry at a time, bounded, with the compression ratio and the checksum checked
// while the bytes come out. It never writes anywhere: the archive is a byte slice, the entries are byte slices.
//
// The standard reader trusts the sizes in the headers; an attacker writes whatever sizes he likes. Read therefore opens the entry
// raw (the compressed bytes, exactly as many as the central directory says), decompresses them itself, counts what comes out
// and what went in, and stops the moment the ratio or the limit is broken.
package kbzip

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// The limits of the agreement (docs/adr/kb5-api.md): entries, total size after expanding, and the ratio of one entry.
// MaxDirectoryBytes bounds the central directory: 1000 entries of at most 46 + 1024 (name) + 1024 (extra) + 1024 (comment) bytes.
const MaxDirectoryBytes = 1000 * (46 + 3*1024)

const (
	DefaultMaxEntries = 1000
	DefaultMaxTotal   = 1 << 30
	MaxRatio          = 100
)

// Limits of one archive; zero values are the defaults.
type Limits struct {
	MaxEntries int
	MaxTotal   int64 // bytes after expanding
}

func (l Limits) entries() int {
	if l.MaxEntries <= 0 {
		return DefaultMaxEntries
	}
	return l.MaxEntries
}

func (l Limits) total() int64 {
	if l.MaxTotal <= 0 {
		return DefaultMaxTotal
	}
	return l.MaxTotal
}

// Errors that refuse a whole archive, or one read.
var (
	ErrNotZip         = errors.New("the body is not a zip archive")
	ErrTooManyEntries = errors.New("the archive has too many entries")
	ErrTooLarge       = errors.New("too large")
	ErrRatio          = errors.New("the compression ratio is above the limit")
	ErrCorrupt        = errors.New("the entry is corrupt")
	ErrDirectory      = errors.New("the central directory is not acceptable")
	ErrOverlap        = errors.New("entries overlap")
)

// media maps the extensions the import takes (the list of the conversion: PDF, Word, PowerPoint, Excel, Markdown, plain text) to
// the media type the original is stored with.
var media = map[string]string{
	".pdf":      "application/pdf",
	".docx":     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".pptx":     "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xlsx":     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".md":       "text/markdown",
	".markdown": "text/markdown",
	".txt":      "text/plain",
}

// archives are the extensions of files that hold other files: not taken, so that no archive is opened inside an archive.
var archives = map[string]bool{".zip": true, ".jar": true, ".war": true, ".gz": true, ".tgz": true, ".tar": true, ".bz2": true, ".xz": true, ".7z": true, ".rar": true, ".zst": true, ".cab": true, ".iso": true}

// IsText says the media type is a text file: its bytes are its own text.
func IsText(mediaType string) bool { return mediaType == "text/markdown" || mediaType == "text/plain" }

// Entry is one file of the archive as the listing sees it. Err is the reason it is refused before it is read ("" = readable).
type Entry struct {
	Index int    // the place of the entry in the central directory
	Name  string // as the archive spells it
	Path  string // normalized: relative, slash-separated, no . or .. (empty when the name was refused)
	Media string
	Err   string

	file *zip.File
}

// Archive is an opened archive.
type Archive struct {
	zr      *zip.Reader
	entries []Entry
	emitted atomic.Int64
}

// Open reads the central directory and classifies the entries. It refuses the whole archive when it is not a zip, has more entries
// than allowed, or says it holds more than the total. limit is the largest file the media type may be (ok false: the type is not
// accepted at all).
func Open(data []byte, lim Limits, limit func(mediaType string) (int64, bool)) (*Archive, error) {
	// the end record is read here, before the standard reader parses the directory: it builds a record in memory for every entry it
	// is told of, so an archive of millions of empty records costs gigabytes to refuse (the review of KB5)
	dirStart, err := preflight(data, lim)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotZip, err)
	}
	if len(zr.File) > lim.entries() {
		return nil, fmt.Errorf("%w: %d entries, at most %d", ErrTooManyEntries, len(zr.File), lim.entries())
	}
	if err := checkSpans(zr, dirStart); err != nil {
		return nil, err
	}
	var declared uint64
	for _, f := range zr.File {
		if declared += f.UncompressedSize64; declared < f.UncompressedSize64 || declared > math.MaxInt64 {
			declared = math.MaxInt64
		}
	}
	if int64(declared) > lim.total() {
		return nil, fmt.Errorf("%w: the entries say %d bytes in total, at most %d", ErrTooLarge, declared, lim.total())
	}
	a := &Archive{zr: zr}
	seen := map[string]bool{}
	for i, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		e := Entry{Index: i, Name: f.Name, file: f}
		a.entries = append(a.entries, e)
		cur := &a.entries[len(a.entries)-1]
		cur.Err = classify(cur, f, seen, limit)
	}
	return a, nil
}

func classify(e *Entry, f *zip.File, seen map[string]bool, limit func(string) (int64, bool)) string {
	if f.Mode()&os.ModeType != 0 {
		return "links and device files are not accepted"
	}
	p, err := CleanPath(f.Name)
	if err != nil {
		return err.Error()
	}
	e.Path = p
	ext := strings.ToLower(path.Ext(p))
	if archives[ext] {
		return "an archive inside the archive is not accepted"
	}
	m, ok := media[ext]
	if !ok {
		return fmt.Sprintf("the type of %q is not accepted (PDF, Word, PowerPoint, Excel, Markdown and text files are)", path.Base(p))
	}
	e.Media = m
	// two names that normalize to the same text, or differ in case only, are one name to a person and to most file systems
	if key := strings.ToLower(p); seen[key] {
		return "the path is a duplicate of an earlier entry after normalizing"
	} else {
		seen[key] = true
	}
	if limit != nil {
		max, ok := limit(m)
		if !ok {
			return "the type of the file is not accepted"
		}
		if f.UncompressedSize64 > uint64(max) {
			return fmt.Sprintf("the file is larger than the limit of its type (%d bytes)", max)
		}
	}
	if f.Method != zip.Store && f.Method != zip.Deflate {
		return "the entry is compressed with a method that is not accepted"
	}
	return ""
}

// Entries are the files of the archive, in the order of the central directory; directories are left out.
func (a *Archive) Entries() []Entry { return a.entries }

// CleanPath normalizes the name of an entry (to NFC), or says why it is refused: it must be valid UTF-8 without control or format
// characters, relative, without backslashes, drive letters, empty segments or . and .. segments. It is the list of names the Workspace
// refuses for a file of a folder upload (tests/vectors/kb-uri-vectors.json), so that one file has one uri whichever way it came.
func CleanPath(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", errors.New("the name is not valid UTF-8")
	}
	if name == "" {
		return "", errors.New("the name is empty")
	}
	for _, r := range name {
		// controls (C0, DEL, C1), and the characters that format or redirect text (bidi controls, joiners, the byte order mark,
		// the soft hyphen, line and paragraph separators): a name is shown to people, and these make one say what it is not
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return "", errors.New("the name has control or formatting characters")
		}
	}
	name = norm.NFC.String(name)
	if strings.Contains(name, `\`) {
		return "", errors.New("the name has a backslash")
	}
	if strings.HasPrefix(name, "/") {
		return "", errors.New("the path is absolute")
	}
	if len(name) >= 3 && name[1] == ':' && name[2] == '/' && (name[0]|0x20 >= 'a' && name[0]|0x20 <= 'z') {
		return "", errors.New("the path is absolute (a drive letter)")
	}
	for _, part := range strings.Split(name, "/") {
		switch part {
		case "..":
			return "", errors.New("the path has a .. component")
		case "":
			return "", errors.New("the path has an empty segment")
		case ".":
			return "", errors.New("the path has a . segment")
		}
	}
	clean := name
	if len(clean) > 1024 {
		return "", errors.New("the path is too long")
	}
	return clean, nil
}

// countingReader counts the bytes the decompressor has taken from the archive.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Read returns the bytes of the entry. It stops with ErrTooLarge when more than max come out, and with ErrRatio when the bytes out are
// more than MaxRatio times the bytes taken in: both are decided from what the stream yields while it is read, not from the sizes the
// headers claim. The checksum of the entry is checked at the end.
func (a *Archive) Read(e Entry, max int64) ([]byte, error) {
	b, _, err := a.ReadN(e, max)
	return b, err
}

func (a *Archive) read(e Entry, max int64) ([]byte, int64, error) {
	f := e.file
	if f == nil {
		return nil, 0, errors.New("not an entry of this archive")
	}
	raw, err := f.OpenRaw()
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	in := &countingReader{r: raw}
	var src io.Reader
	switch f.Method {
	case zip.Store:
		src = in
	case zip.Deflate:
		fr := flate.NewReader(in)
		defer fr.Close()
		src = fr
	default:
		return nil, 0, fmt.Errorf("%w: compression method %d", ErrCorrupt, f.Method)
	}
	// the buffer is sized by what the header says, up to the limit; what the stream really yields is counted as it comes
	hint := int64(f.UncompressedSize64)
	if hint > max || hint < 0 {
		hint = max
	}
	out := bytes.NewBuffer(make([]byte, 0, hint))
	sum := crc32.NewIEEE()
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > max {
				return nil, total, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, max)
			}
			if total > MaxRatio*max64(in.n, 1) {
				return nil, total, fmt.Errorf("%w: %d bytes came out of %d", ErrRatio, total, in.n)
			}
			out.Write(buf[:n])
			sum.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, total, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
	}
	// the final check, on the whole entry: what the compressed stream really took, however small the entry
	if total > MaxRatio*max64(in.n, 1) {
		return nil, total, fmt.Errorf("%w: %d bytes came out of %d", ErrRatio, total, in.n)
	}
	if sum.Sum32() != f.CRC32 {
		return nil, total, fmt.Errorf("%w: the checksum does not match", ErrCorrupt)
	}
	return out.Bytes(), total, nil
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// preflight reads the end of central directory record (and, when it says so, the ZIP64 locator and record) and refuses an archive whose
// directory says more entries than allowed, is larger than MaxDirectoryBytes, or lies outside the file. It returns where the directory begins.
func preflight(data []byte, lim Limits) (int64, error) {
	n := len(data)
	from := max(0, n-(65535+22))
	at := bytes.LastIndex(data[from:], []byte("PK\x05\x06"))
	if at < 0 || n-(from+at) < 22 {
		return 0, fmt.Errorf("%w: no end of central directory record", ErrNotZip)
	}
	eocd := data[from+at:]
	eocdOff := int64(from + at)
	count := uint64(binary.LittleEndian.Uint16(eocd[10:]))
	size := uint64(binary.LittleEndian.Uint32(eocd[12:]))
	off := uint64(binary.LittleEndian.Uint32(eocd[16:]))
	if count == 0xffff || size == 0xffffffff || off == 0xffffffff {
		// ZIP64: the locator is the 20 bytes before the end record, and points to the record
		if eocdOff < 20 || !bytes.Equal(data[eocdOff-20:eocdOff-16], []byte("PK\x06\x07")) {
			return 0, fmt.Errorf("%w: the ZIP64 locator is missing", ErrDirectory)
		}
		rec := binary.LittleEndian.Uint64(data[eocdOff-12:])
		if rec > uint64(eocdOff) || uint64(eocdOff)-rec < 56 || !bytes.Equal(data[rec:rec+4], []byte("PK\x06\x06")) {
			return 0, fmt.Errorf("%w: the ZIP64 record is missing", ErrDirectory)
		}
		count = binary.LittleEndian.Uint64(data[rec+32:])
		size = binary.LittleEndian.Uint64(data[rec+40:])
		off = binary.LittleEndian.Uint64(data[rec+48:])
	}
	if count > uint64(lim.entries()) {
		return 0, fmt.Errorf("%w: %d entries, at most %d", ErrTooManyEntries, count, lim.entries())
	}
	if size > MaxDirectoryBytes {
		return 0, fmt.Errorf("%w: the directory is %d bytes, at most %d", ErrDirectory, size, MaxDirectoryBytes)
	}
	if off > uint64(n) || size > uint64(n)-off {
		return 0, fmt.Errorf("%w: the directory lies outside the file", ErrDirectory)
	}
	return int64(off), nil
}

// checkSpans refuses an archive whose entries' data overlap each other or run past the start of the directory: the way to make a few
// kilobytes of archive "contain" gigabytes is many entries over the same bytes.
func checkSpans(zr *zip.Reader, dirStart int64) error {
	type span struct{ from, to int64 }
	var spans []span
	for _, f := range zr.File {
		if f.CompressedSize64 == 0 {
			continue
		}
		off, err := f.DataOffset()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrOverlap, err)
		}
		if f.CompressedSize64 > uint64(dirStart) || off+int64(f.CompressedSize64) > dirStart {
			return fmt.Errorf("%w: the data of %q lie outside the file's data", ErrOverlap, "an entry")
		}
		spans = append(spans, span{off, off + int64(f.CompressedSize64)})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
	for i := 1; i < len(spans); i++ {
		if spans[i].from < spans[i-1].to {
			return fmt.Errorf("%w: the data of two entries are the same bytes", ErrOverlap)
		}
	}
	return nil
}

// ReadN is Read that also says how many bytes came out of the entry, however the read ended.
func (a *Archive) ReadN(e Entry, max int64) ([]byte, int64, error) {
	b, n, err := a.read(e, max)
	a.emitted.Add(n)
	return b, n, err
}

// Emitted is every byte any read of this archive has produced, the reads that failed included.
func (a *Archive) Emitted() int64 { return a.emitted.Load() }
