package sealedfile

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"

	"filippo.io/age"
)

// File is an opened file that is read by offset. It is safe for concurrent use when its source is.
type File struct {
	// Fields are the fields of the host in the first line.
	Fields map[string]string
	// Size and SHA256 are what the last line says about the content. Open has checked the size; only Verify compares the sum.
	Size   int64
	SHA256 string

	plain io.ReaderAt
	first int64
	parts *Parts
}

// Open opens a file of the given sealed size by offset. It compares the id before it asks for a key, and reads the header, the first and the last piece; so a
// file that was cut is refused here. The newer headers are those of this id, the newest first.
func Open(ctx context.Context, src io.ReaderAt, sealedSize int64, id string, identities []Identity, newer ...[]byte) (*File, error) {
	header, err := age.ExtractHeader(io.NewSectionReader(src, 0, sealedSize))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrForm, err)
	}
	key, err := fileKey(ctx, header, id, identities, newer)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	plain, size, err := age.DecryptReaderAt(src, sealedSize, age.NewInjectedFileKeyIdentity(bytes.Clone(key)))
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	f := &File{plain: plain}
	line, fields, err := readFirstLine(bufio.NewReaderSize(io.NewSectionReader(plain, 0, size), MaxFirstLine))
	if err != nil {
		return nil, err
	}
	f.first, f.Fields = int64(line), fields
	if size < f.first+int64(lastLineSize) {
		return nil, fmt.Errorf("%w: no last line", ErrForm)
	}
	last := make([]byte, lastLineSize)
	if n, err := plain.ReadAt(last, size-int64(lastLineSize)); n != lastLineSize {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	if f.Size, f.SHA256, err = readLastLine(last); err != nil {
		return nil, err
	}
	if f.Size != size-f.first-int64(lastLineSize) {
		return nil, ErrDamaged
	}
	head := make([]byte, len(header)+nonceSize)
	if n, err := src.ReadAt(head, 0); n != len(head) {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	if f.parts, err = newParts(key, head, f.first, f.Size); err != nil {
		return nil, err
	}
	return f, nil
}

// Parts reads ranges of the content with one request each. It stays usable without the source of the file.
func (f *File) Parts() *Parts { return f.parts }

// Content is a new reader of the content, by offset and in order. What it gives is what was sealed, or an error.
func (f *File) Content() *io.SectionReader { return io.NewSectionReader(f.plain, f.first, f.Size) }

// Verify reads the whole content and compares its sum with the last line.
func (f *File) Verify() error {
	h := sha256.New()
	if _, err := io.Copy(h, f.Content()); err != nil {
		return fmt.Errorf("sealedfile: %w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return ErrDamaged
	}
	return nil
}

// Stream is an opened file that is read from the front to the end.
type Stream struct {
	// Fields are the fields of the host in the first line.
	Fields map[string]string

	in   *bufio.Reader
	hash hash.Hash
	size int64
	err  error
}

// OpenStream opens a file that comes as a stream. THE CONTENT IS COMPLETE ONLY WHEN Read HAS RETURNED io.EOF: a file that was cut or changed gives octets first and
// the error after them. So a restore writes to a temporary place, and gives the file its name at io.EOF. The newer headers are as in Open.
func OpenStream(ctx context.Context, src io.Reader, id string, identities []Identity, newer ...[]byte) (*Stream, error) {
	var read bytes.Buffer
	header, err := age.ExtractHeader(io.TeeReader(src, &read))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrForm, err)
	}
	key, err := fileKey(ctx, header, id, identities, newer)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	plain, err := age.Decrypt(io.MultiReader(&read, src), age.NewInjectedFileKeyIdentity(bytes.Clone(key)))
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	s := &Stream{in: bufio.NewReaderSize(plain, 64<<10), hash: sha256.New()}
	if _, s.Fields, err = readFirstLine(s.in); err != nil {
		return nil, err
	}
	return s, nil
}

// Read gives the content. io.EOF comes only after the last line was read and compared.
func (s *Stream) Read(p []byte) (int, error) {
	if s.err != nil || len(p) == 0 {
		return 0, s.err
	}
	// The last line is held back: it is there as soon as nothing comes after it.
	b, err := s.in.Peek(lastLineSize + 1)
	if len(b) > lastLineSize {
		b, _ = s.in.Peek(min(s.in.Buffered(), lastLineSize+len(p)))
		n := copy(p, b[:len(b)-lastLineSize])
		_, _ = s.in.Discard(n)
		s.hash.Write(p[:n])
		s.size += int64(n)
		return n, nil
	}
	s.err = err
	if errors.Is(err, io.EOF) {
		s.err = io.EOF
		size, sum, err := readLastLine(b)
		switch {
		case err != nil:
			s.err = err
		case size != s.size || sum != hex.EncodeToString(s.hash.Sum(nil)):
			s.err = ErrDamaged
		}
	}
	return 0, s.err
}

// readFirstLine reads the first line and returns its length and its fields.
func readFirstLine(in *bufio.Reader) (int, map[string]string, error) {
	var line []byte
	for !bytes.HasSuffix(line, []byte("\n")) {
		c, err := in.ReadByte()
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, nil, fmt.Errorf("sealedfile: %w", err)
		}
		if err != nil || len(line) == MaxFirstLine {
			return 0, nil, fmt.Errorf("%w: no first line", ErrForm)
		}
		line = append(line, c)
	}
	object, ok := bytes.CutPrefix(line, []byte(Form+" "))
	if !ok {
		return 0, nil, fmt.Errorf("%w: another first line", ErrForm)
	}
	fields, err := readFields(object)
	return len(line), fields, err
}

// readFields reads one JSON object of texts. A name that comes twice is refused, because two readers could see two values.
func readFields(object []byte) (map[string]string, error) {
	bad := fmt.Errorf("%w: the fields", ErrForm)
	d := json.NewDecoder(bytes.NewReader(object))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, bad
	}
	fields := map[string]string{}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, bad
		}
		v, err := d.Token()
		if err != nil {
			return nil, bad
		}
		name, ok := k.(string)
		value, isText := v.(string)
		if _, twice := fields[name]; !ok || !isText || twice {
			return nil, bad
		}
		fields[name] = value
	}
	if _, err := d.Token(); err != nil { // the closing brace
		return nil, bad
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, bad
	}
	return fields, nil
}

// readLastLine reads the last line, which has one form only.
func readLastLine(line []byte) (int64, string, error) {
	if len(line) == lastLineSize {
		parts := strings.Split(string(line[1:lastLineSize-1]), " ")
		if len(parts) == 3 {
			size, err := strconv.ParseInt(parts[1], 10, 64)
			sum, err2 := hex.DecodeString(parts[2])
			if err == nil && err2 == nil && size >= 0 && lastLine(size, sum) == string(line) {
				return size, parts[2], nil
			}
		}
	}
	return 0, "", fmt.Errorf("%w: the last line", ErrForm)
}
