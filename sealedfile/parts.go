package sealedfile

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"filippo.io/age"
	"golang.org/x/crypto/chacha20poly1305"
)

// The pieces of age (age-encryption.org/v1, "Payload"): 16 octets behind the header, then pieces of 64 KiB, each with 16 octets more. The nonce of a piece is its
// number and a mark for the last one, so a piece in another place, and an end in another place, does not open.
const (
	nonceSize = 16
	pieceSize = 64 << 10
	tagSize   = chacha20poly1305.Overhead
)

// sealedSize is the size of a sealed file.
func sealedSize(header, first, size int64) int64 {
	plain := first + size + int64(lastLineSize)
	return header + nonceSize + plain + (plain+pieceSize-1)/pieceSize*tagSize
}

// Parts reads ranges of the content of one file, each with ONE request to the store: Span says which sealed octets to ask for, and Range opens them as they
// arrive. It holds the key of the content and no source, so a host may keep it for several ranges. It is safe for concurrent use.
//
// It never says that the file is complete. A piece that was changed, or that is not the one of this place, is refused; the end of the file is seen only by a range
// that reaches it. Open and OpenStream check the whole.
type Parts struct {
	aead        cipher.AEAD
	start       int64 // of the first piece, in the sealed file
	first, size int64 // the first line, and the content
}

// OpenKnown opens a file from what its host wrote down when it was sealed, with no request but the one for head: the first s.HeaderSize+16 octets of the file, which
// a host may also keep in its own list. Of s it uses the four sizes. They must agree with each other, so one wrong size is refused here. It compares the id before
// it asks for a key. The newer headers are as in Open.
//
// THE SIZES ARE THE HOST'S WORD: two wrong ones that agree would move the place of a range. A range that touches the first piece finds that; others cannot.
func OpenKnown(ctx context.Context, head []byte, s Sum, id string, identities []Identity, newer ...[]byte) (*Parts, error) {
	if s.Size < 0 || s.FirstLineSize < minFirstLine || s.FirstLineSize > MaxFirstLine || s.HeaderSize != int64(len(head))-nonceSize ||
		s.Size > s.SealedSize || s.SealedSize != sealedSize(s.HeaderSize, s.FirstLineSize, s.Size) {
		return nil, fmt.Errorf("%w: the sizes do not agree", ErrForm)
	}
	header, err := age.ExtractHeader(bytes.NewReader(head))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrForm, err)
	}
	if int64(len(header)) != s.HeaderSize {
		return nil, fmt.Errorf("%w: a header of %d octets, not %d", ErrForm, len(header), s.HeaderSize)
	}
	key, err := fileKey(ctx, header, id, identities, newer)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return newParts(key, head, s.FirstLineSize, s.Size)
}

// minFirstLine is a first line with no field.
const minFirstLine = int64(len(Form) + len(" {}\n"))

func newParts(fileKey, head []byte, first, size int64) (*Parts, error) {
	key, err := hkdf.Key(sha256.New, fileKey, head[len(head)-nonceSize:], "payload", chacha20poly1305.KeySize)
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	defer clear(key)
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	return &Parts{aead: aead, start: int64(len(head)), first: first, size: size}, nil
}

// Size is the size of the content.
func (p *Parts) Size() int64 { return p.size }

func (p *Parts) plain() int64 { return p.first + p.size + int64(lastLineSize) }

// pieces are the first and the last piece of a range that is not empty.
func (p *Parts) pieces(offset, length int64) (from, to int64) {
	return (p.first + offset) / pieceSize, (p.first + offset + length - 1) / pieceSize
}

// Span is the place of a range in the sealed file: ask the store for exactly these octets. A range that is not inside the content is refused; an empty one needs
// no octets.
func (p *Parts) Span(offset, length int64) (sealedOffset, sealedLength int64, err error) {
	if offset < 0 || length < 0 || offset > p.size || length > p.size-offset {
		return 0, 0, fmt.Errorf("%w: a range outside the content", ErrOptions)
	}
	if length == 0 {
		return p.start, 0, nil
	}
	from, to := p.pieces(offset, length)
	plain := min((to+1)*pieceSize, p.plain()) - from*pieceSize
	return p.start + from*(pieceSize+tagSize), plain + (to-from+1)*tagSize, nil
}

// Range opens a range of the content. src gives the octets of its Span, from their beginning. What the reader gives is what was sealed at this place, or an error:
// io.EOF comes only when the whole range was given. It reads no octet of src behind the span, and does not close it.
func (p *Parts) Range(src io.Reader, offset, length int64) (io.Reader, error) {
	if _, _, err := p.Span(offset, length); err != nil {
		return nil, err
	}
	r := &rangeReader{p: p, src: src, left: length}
	if length > 0 {
		r.piece, _ = p.pieces(offset, length)
		r.skip = p.first + offset - r.piece*pieceSize
		r.buf = make([]byte, pieceSize+tagSize)
	}
	return r, nil
}

type rangeReader struct {
	p     *Parts
	src   io.Reader
	piece int64  // the next piece
	skip  int64  // octets of the next piece before the range
	left  int64  // octets of the range that are still to come
	buf   []byte // one sealed piece
	open  []byte // what is open of it, inside buf
	err   error
}

func (r *rangeReader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for r.err == nil && len(r.open) == 0 {
		if r.left == 0 {
			r.err = io.EOF
			break
		}
		r.next()
	}
	if r.err != nil {
		return 0, r.err
	}
	n := copy(b, r.open)
	r.open = r.open[n:]
	r.left -= int64(n)
	return n, nil
}

// next opens one piece, and leaves in open what the range needs of it.
func (r *rangeReader) next() {
	plain, last := r.p.plain(), byte(0)
	size := min(pieceSize, plain-r.piece*pieceSize)
	if (r.piece+1)*pieceSize >= plain {
		last = 1
	}
	sealed := r.buf[:size+tagSize]
	if _, err := io.ReadFull(r.src, sealed); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		r.err = fmt.Errorf("sealedfile: %w", err)
		return
	}
	var nonce [chacha20poly1305.NonceSize]byte
	binary.BigEndian.PutUint64(nonce[3:11], uint64(r.piece)) //nolint:gosec // the number of a piece is never negative
	nonce[11] = last
	open, err := r.p.aead.Open(sealed[:0], nonce[:], sealed, nil)
	if err != nil {
		r.err = fmt.Errorf("%w: piece %d does not open", ErrDamaged, r.piece)
		return
	}
	// The first line is always inside the first piece, and has one line feed, at its end.
	if r.piece == 0 && (!bytes.HasPrefix(open, []byte(Form+" ")) || int64(bytes.IndexByte(open, '\n')) != r.p.first-1) {
		r.err = fmt.Errorf("%w: another first line", ErrForm)
		return
	}
	open = open[r.skip:]
	r.piece, r.skip = r.piece+1, 0
	r.open = open[:min(int64(len(open)), r.left)]
}
