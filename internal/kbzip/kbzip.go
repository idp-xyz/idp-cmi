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
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path"
	"strings"
	"unicode/utf8"
)

// The limits of the agreement (docs/adr/kb5-api.md): entries, total size after expanding, and the ratio of one entry.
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
}

// Open reads the central directory and classifies the entries. It refuses the whole archive when it is not a zip, has more entries
// than allowed, or says it holds more than the total. limit is the largest file the media type may be (ok false: the type is not
// accepted at all).
func Open(data []byte, lim Limits, limit func(mediaType string) (int64, bool)) (*Archive, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotZip, err)
	}
	if len(zr.File) > lim.entries() {
		return nil, fmt.Errorf("%w: %d entries, at most %d", ErrTooManyEntries, len(zr.File), lim.entries())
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
	if seen[p] {
		return "the path is a duplicate of an earlier entry after normalizing"
	}
	seen[p] = true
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

// CleanPath normalizes the name of an entry, or says why it is refused: it must be valid UTF-8 without control characters,
// relative, without backslashes, drive letters or .. components. The result has no empty or . components.
func CleanPath(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", errors.New("the name is not valid UTF-8")
	}
	if name == "" {
		return "", errors.New("the name is empty")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("the name has control characters")
		}
	}
	if strings.Contains(name, `\`) {
		return "", errors.New("the name has a backslash")
	}
	if strings.HasPrefix(name, "/") {
		return "", errors.New("the path is absolute")
	}
	if len(name) >= 2 && name[1] == ':' {
		return "", errors.New("the path is absolute (a drive letter)")
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", errors.New("the path has a .. component")
		}
	}
	clean := path.Clean(name)
	if clean == "." || clean == "" || strings.HasSuffix(name, "/") {
		return "", errors.New("the name is not a file")
	}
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
	f := e.file
	if f == nil {
		return nil, errors.New("not an entry of this archive")
	}
	raw, err := f.OpenRaw()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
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
		return nil, fmt.Errorf("%w: compression method %d", ErrCorrupt, f.Method)
	}
	var out bytes.Buffer
	sum := crc32.NewIEEE()
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > max {
				return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, max)
			}
			if total > MaxRatio*max64(in.n, 1) {
				return nil, fmt.Errorf("%w: %d bytes came out of %d", ErrRatio, total, in.n)
			}
			out.Write(buf[:n])
			sum.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
	}
	// the final check, on the whole entry: what the compressed stream really took, however small the entry
	if total > MaxRatio*max64(in.n, 1) {
		return nil, fmt.Errorf("%w: %d bytes came out of %d", ErrRatio, total, in.n)
	}
	if sum.Sum32() != f.CRC32 {
		return nil, fmt.Errorf("%w: the checksum does not match", ErrCorrupt)
	}
	return out.Bytes(), nil
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
