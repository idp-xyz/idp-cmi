// Package kbzip reads the archive of a knowledge import (ADR-0001 D81): it lists the entries and says, before anything is read,
// which of them are refused and why; it reads one entry at a time, bounded, with the compression ratio and the checksum checked
// while the bytes come out. It never writes anywhere: the archive is a byte slice, the entries are byte slices.
//
// The standard reader trusts the sizes in the headers; an attacker writes whatever sizes he likes. Read therefore opens the entry
// raw (the compressed bytes, exactly as many as the central directory says), decompresses them itself, counts what comes out
// and what went in, and stops the moment the ratio or the limit is broken.
package kbzip

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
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

	file *zfile
}

// Archive is an opened archive.
type Archive struct {
	entries []Entry
	emitted atomic.Int64
}

// Open reads the central directory and classifies the entries. It refuses the whole archive when it is not a zip, has more entries
// than allowed, or says it holds more than the total. limit is the largest file the media type may be (ok false: the type is not
// accepted at all).
//
// The standard reader is not used for the listing: it builds a record for every header it finds from the start of the directory until
// one does not parse, whatever the end record says, so an end record that lies (count 1, size 46, millions of headers after it) costs
// gigabytes to refuse. The directory is walked here instead, by the count and the size the end record gives, after both were checked,
// and it has to end exactly where the end record (or the ZIP64 end record) begins. The base offset and the ZIP64 choice are those of
// archive/zip, so an archive that has data in front of it (a self-extracting one) reads as it does there.
func Open(data []byte, lim Limits, limit func(mediaType string) (int64, bool)) (*Archive, error) {
	files, base, dirStart, err := listDirectory(data, lim)
	if err != nil {
		return nil, err
	}
	if err := locate(data, files, base, dirStart); err != nil {
		return nil, err
	}
	var declared uint64
	for _, f := range files {
		if declared += f.uncomp; declared < f.uncomp || declared > math.MaxInt64 {
			declared = math.MaxInt64
		}
	}
	if int64(declared) > lim.total() {
		return nil, fmt.Errorf("%w: the entries say %d bytes in total, at most %d", ErrTooLarge, declared, lim.total())
	}
	a := &Archive{}
	seen := map[string]bool{}
	for i, f := range files {
		if f.dir {
			continue
		}
		e := Entry{Index: i, Name: f.name, file: f}
		a.entries = append(a.entries, e)
		cur := &a.entries[len(a.entries)-1]
		cur.Err = classify(cur, f, seen, limit)
	}
	return a, nil
}

// zfile is a central directory record, as far as the import needs it, and (after locate) the bytes of the entry as the archive holds
// them.
type zfile struct {
	name         string
	method       uint16
	crc          uint32
	comp, uncomp uint64
	off          uint64 // of the local header, from the start of the archive proper
	dir, special bool   // a directory; a link or a device file
	raw          []byte
}

const (
	methodStore   = 0
	methodDeflate = 8
)

func rd16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func rd32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func rd64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }

// listDirectory finds the directory and walks its headers: at most the entries allowed, at most the count the end record gives, in at most
// the bytes it gives, and the walk has to end exactly at the end of the directory.
func listDirectory(data []byte, lim Limits) (files []*zfile, base, dirStart int64, err error) {
	n := int64(len(data))
	from := max(0, int(n)-(65535+22))
	at := bytes.LastIndex(data[from:], []byte("PK\x05\x06"))
	if at < 0 || int(n)-(from+at) < 22 {
		return nil, 0, 0, fmt.Errorf("%w: no end of central directory record", ErrNotZip)
	}
	eo := int64(from + at)
	b := data[eo:]
	if int(rd16(b[20:])) > len(b)-22 {
		return nil, 0, 0, fmt.Errorf("%w: the comment of the end record runs past the file", ErrNotZip)
	}
	records, size, off := uint64(rd16(b[10:])), uint64(rd32(b[12:])), uint64(rd32(b[16:]))
	endOff := eo // where the directory has to end
	// the same test as archive/zip (including its comparison of the size with 0xffff): these values say the archive may be ZIP64
	if records == 0xffff || size == 0xffff || off == 0xffffffff {
		if eo >= 20 && rd32(data[eo-20:]) == 0x07064b50 {
			p := rd64(data[eo-12:])
			if p > uint64(eo) || uint64(eo)-p < 56 || rd32(data[p:]) != 0x06064b50 {
				return nil, 0, 0, fmt.Errorf("%w: the ZIP64 end record is missing", ErrDirectory)
			}
			records, size, off = rd64(data[p+32:]), rd64(data[p+40:]), rd64(data[p+48:])
			endOff = int64(p)
		}
	}
	if records > uint64(lim.entries()) {
		return nil, 0, 0, fmt.Errorf("%w: %d entries, at most %d", ErrTooManyEntries, records, lim.entries())
	}
	if size > MaxDirectoryBytes {
		return nil, 0, 0, fmt.Errorf("%w: the directory is %d bytes, at most %d", ErrDirectory, size, MaxDirectoryBytes)
	}
	if off > uint64(n) {
		return nil, 0, 0, fmt.Errorf("%w: the directory lies outside the file", ErrDirectory)
	}
	base = endOff - int64(size) - int64(off)
	if o := base + int64(off); o < 0 || o >= n {
		if !(o == n && size == 0 && records == 0) {
			return nil, 0, 0, fmt.Errorf("%w: the directory lies outside the file", ErrDirectory)
		}
	}
	// archive/zip: a base offset above zero is taken only when no header is found where the end record says the directory is
	if base > 0 && int64(off)+46 <= n && rd32(data[off:]) == 0x02014b50 {
		base = 0
	}
	if base < 0 {
		return nil, 0, 0, fmt.Errorf("%w: the directory lies outside the file", ErrDirectory)
	}
	dirStart = base + int64(off)
	if dirStart+int64(size) != endOff {
		return nil, 0, 0, fmt.Errorf("%w: the directory does not end where the end record begins", ErrDirectory)
	}
	pos, end := dirStart, dirStart+int64(size)
	for i := uint64(0); i < records; i++ {
		if pos+46 > end || rd32(data[pos:]) != 0x02014b50 {
			return nil, 0, 0, fmt.Errorf("%w: the directory holds fewer entries than it counts", ErrDirectory)
		}
		h := data[pos : pos+46]
		nl, el, cl := int64(rd16(h[28:])), int64(rd16(h[30:])), int64(rd16(h[32:]))
		if pos+46+nl+el+cl > end {
			return nil, 0, 0, fmt.Errorf("%w: an entry runs past the directory", ErrDirectory)
		}
		f := &zfile{name: string(data[pos+46 : pos+46+nl]), method: rd16(h[10:]), crc: rd32(h[16:]), comp: uint64(rd32(h[20:])), uncomp: uint64(rd32(h[24:])), off: uint64(rd32(h[42:]))}
		attrs, creator := rd32(h[38:]), h[5]
		if creator == 3 || creator == 19 { // made on Unix or macOS: the mode is in the high half of the attributes
			switch (attrs >> 16) & 0xf000 {
			case 0x4000:
				f.dir = true
			case 0xa000, 0x2000, 0x6000, 0x1000, 0xc000: // a link, a character or block device, a pipe, a socket
				f.special = true
			}
		} else if (creator == 0 || creator == 10 || creator == 14) && attrs&0x10 != 0 {
			f.dir = true
		}
		if strings.HasSuffix(f.name, "/") {
			f.dir = true
		}
		// the ZIP64 extra field carries the sizes and the offset that did not fit
		needUncomp, needComp, needOff := f.uncomp == 0xffffffff, f.comp == 0xffffffff, f.off == 0xffffffff
		if needUncomp || needComp || needOff {
			extra := data[pos+46+nl : pos+46+nl+el]
			for len(extra) >= 4 {
				id, sz := rd16(extra), int(rd16(extra[2:]))
				if 4+sz > len(extra) {
					break
				}
				if id == 1 {
					f64 := extra[4 : 4+sz]
					take := func(need bool, dst *uint64) bool {
						if !need {
							return true
						}
						if len(f64) < 8 {
							return false
						}
						*dst, f64 = rd64(f64), f64[8:]
						return true
					}
					if !take(needUncomp, &f.uncomp) || !take(needComp, &f.comp) || !take(needOff, &f.off) {
						return nil, 0, 0, fmt.Errorf("%w: a ZIP64 extra field is too short", ErrDirectory)
					}
				}
				extra = extra[4+sz:]
			}
		}
		files = append(files, f)
		pos += 46 + nl + el + cl
	}
	if pos != end {
		return nil, 0, 0, fmt.Errorf("%w: the directory holds more than the entries it counts", ErrDirectory)
	}
	return files, base, dirStart, nil
}

// locate finds the bytes of every entry and refuses the archive when the data of two entries overlap or an entry's data lie outside the
// part of the file before the directory: the way to make a few kilobytes "contain" gigabytes is many entries over the same bytes.
func locate(data []byte, files []*zfile, base, dirStart int64) error {
	type span struct{ from, to int64 }
	var spans []span
	for _, f := range files {
		if f.dir || f.comp == 0 {
			continue
		}
		o := base + int64(f.off)
		if f.off > uint64(dirStart) || o < 0 || o+30 > dirStart || rd32(data[o:]) != 0x04034b50 {
			return fmt.Errorf("%w: the local header of an entry is not where the directory says", ErrOverlap)
		}
		start := o + 30 + int64(rd16(data[o+26:])) + int64(rd16(data[o+28:]))
		if f.comp > uint64(dirStart) || start > dirStart || start+int64(f.comp) > dirStart {
			return fmt.Errorf("%w: the data of an entry lie outside the file's data", ErrOverlap)
		}
		f.raw = data[start : start+int64(f.comp)]
		spans = append(spans, span{start, start + int64(f.comp)})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
	for i := 1; i < len(spans); i++ {
		if spans[i].from < spans[i-1].to {
			return fmt.Errorf("%w: the data of two entries are the same bytes", ErrOverlap)
		}
	}
	return nil
}

func classify(e *Entry, f *zfile, seen map[string]bool, limit func(string) (int64, bool)) string {
	if f.special {
		return "links and device files are not accepted"
	}
	p, err := CleanPath(f.name)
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
		if f.uncomp > uint64(max) {
			return fmt.Sprintf("the file is larger than the limit of its type (%d bytes)", max)
		}
	}
	if f.method != methodStore && f.method != methodDeflate {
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
	if len(name) >= 2 && name[1] == ':' && (name[0]|0x20 >= 'a' && name[0]|0x20 <= 'z') {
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
	raw := bytes.NewReader(f.raw)
	in := &countingReader{r: raw}
	var src io.Reader
	switch f.method {
	case methodStore:
		src = in
	case methodDeflate:
		fr := flate.NewReader(in)
		defer fr.Close()
		src = fr
	default:
		return nil, 0, fmt.Errorf("%w: compression method %d", ErrCorrupt, f.method)
	}
	// the buffer is sized by what the header says, up to the limit; what the stream really yields is counted as it comes
	hint := int64(f.uncomp)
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
	if sum.Sum32() != f.crc {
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

// ReadN is Read that also says how many bytes came out of the entry, however the read ended.
func (a *Archive) ReadN(e Entry, max int64) ([]byte, int64, error) {
	b, n, err := a.read(e, max)
	a.emitted.Add(n)
	return b, n, err
}

// Emitted is every byte any read of this archive has produced, the reads that failed included.
func (a *Archive) Emitted() int64 { return a.emitted.Load() }
