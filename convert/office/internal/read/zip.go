package read

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/binary"
	"io"
	"slices"
	"strings"
)

// compoundMagic begins a compound file: an old binary document of Office, and every encrypted OOXML file.
const compoundMagic = "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"

func isCompound(data []byte) bool { return bytes.HasPrefix(data, []byte(compoundMagic)) }

// encryptedPackage reports whether a compound file holds a stream named EncryptedPackage. An entry of its directory is 128 bytes
// that begin at a multiple of 128 of the file: the name in UTF-16, its length at 64 and its kind at 66. So the file is looked
// through once, and no chain of its sectors is followed.
func encryptedPackage(data []byte) bool {
	const name = "E\x00n\x00c\x00r\x00y\x00p\x00t\x00e\x00d\x00P\x00a\x00c\x00k\x00a\x00g\x00e\x00\x00\x00"
	const stream = 2
	for at := 512; at+128 <= len(data); at += 128 {
		entry := data[at : at+128]
		if binary.LittleEndian.Uint16(entry[64:]) == uint16(len(name)) && entry[66] == stream && string(entry[:len(name)]) == name {
			return true
		}
	}
	return false
}

// pkg is an open zip of parts.
type pkg struct {
	limits Limits
	// parts are the entries by their name in lower case: the names of parts do not differ by case alone.
	parts map[string]*zip.File
	// total, elements and attributes count what was read of all parts.
	total                uint64
	elements, attributes int
}

const (
	localHeader    = "PK\x03\x04"
	centralHeader  = "PK\x01\x02"
	localHeaderLen = 30
)

// open reads the directory of a zip, and holds it to the rules that no entry is there twice and no two entries share bytes.
func open(data []byte, limits Limits) (*pkg, error) {
	if !bytes.HasPrefix(data, []byte(localHeader)) {
		return nil, ErrKind
	}
	// The entries are counted before the directory is read into memory, and by what is there, not by what the end of the zip says.
	if bytes.Count(data, []byte(centralHeader)) > limits.Entries {
		return nil, ErrBound
	}
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, ErrBroken
	}
	p := &pkg{limits: limits, parts: make(map[string]*zip.File, len(r.File))}
	type span struct{ from, to uint64 }
	spans := make([]span, 0, len(r.File))
	for _, f := range r.File {
		if f.Flags&1 != 0 {
			return nil, ErrEncrypted
		}
		if f.Method != zip.Store && f.Method != zip.Deflate {
			return nil, ErrBroken
		}
		name := strings.ToLower(f.Name)
		if _, twice := p.parts[name]; twice {
			return nil, ErrBroken
		}
		p.parts[name] = f
		at, err := f.DataOffset()
		if err != nil || at < localHeaderLen || f.CompressedSize64 > uint64(len(data))-min(uint64(len(data)), uint64(at)) {
			return nil, ErrBroken
		}
		spans = append(spans, span{uint64(at) - localHeaderLen, uint64(at) + f.CompressedSize64})
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	for i := 1; i < len(spans); i++ {
		if spans[i].from < spans[i-1].to {
			return nil, ErrBroken
		}
	}
	return p, nil
}

func (p *pkg) has(name string) bool { return p.parts[strings.ToLower(name)] != nil }

// reader is one part as it is unpacked, held to the limits. It gives bytes one at a time, so that the XML reader adds no buffer of
// its own and the bytes of one token can be counted.
type reader struct {
	p       *pkg
	src     io.ReadCloser
	packed  uint64
	n       uint64 // unpacked
	token   int    // the bytes since the last token
	buf     []byte
	at, end int
	err     error // the first error, which holds
}

// part opens a part by its name. A name that is not there is broken: what names it says that it is.
func (p *pkg) part(name string) (*reader, error) {
	f := p.parts[strings.ToLower(name)]
	if f == nil {
		return nil, ErrBroken
	}
	src, err := f.Open()
	if err != nil {
		return nil, ErrBroken
	}
	return &reader{p: p, src: src, packed: f.CompressedSize64, buf: make([]byte, 32<<10)}, nil
}

func (r *reader) Close() { _ = r.src.Close() }

func (r *reader) fill() error {
	for r.at == r.end {
		if r.err != nil {
			return r.err
		}
		n, err := r.src.Read(r.buf)
		r.at, r.end = 0, n
		r.n += uint64(n)       //nolint:gosec // not negative
		r.p.total += uint64(n) //nolint:gosec // not negative
		l := r.p.limits
		switch {
		case r.n > l.PartBytes, r.p.total > l.TotalBytes, r.n > l.RatioFree && r.n/l.Ratio > r.packed:
			r.at, r.end, r.err = 0, 0, ErrBound
		case err == io.EOF:
			r.err = io.EOF
		case err != nil: // a damaged stream, a wrong checksum or a wrong size
			r.at, r.end, r.err = 0, 0, ErrBroken
		}
	}
	return nil
}

// ReadByte is what the XML reader calls.
func (r *reader) ReadByte() (byte, error) {
	if err := r.fill(); err != nil {
		return 0, err
	}
	if r.token++; r.token > r.p.limits.TokenBytes {
		r.at, r.end, r.err = 0, 0, ErrBound
		return 0, r.err
	}
	c := r.buf[r.at]
	r.at++
	return c, nil
}

// Read is there for the type of the XML reader's argument, and for the parts that are no XML.
func (r *reader) Read(b []byte) (int, error) {
	if err := r.fill(); err != nil {
		return 0, err
	}
	n := copy(b, r.buf[r.at:r.end])
	r.at += n
	return n, nil
}
