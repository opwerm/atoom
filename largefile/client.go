package largefile

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
)

// Client is a driver of the port: on a socket, or mounted in this process.
type Client = largefilev1alpha1connect.LargeFileServiceClient

// DeleteClient is the delete service of a driver that serves it. A driver that does not answers every call unimplemented.
type DeleteClient = largefilev1alpha1connect.LargeFileDeleteServiceClient

// Put sends the file f, whose bytes r gives, with one message of [ChunkBytes] in memory. The driver checks the bytes against f, so
// an r that changed since f was computed is refused. When r returns an error the stream is broken off, nothing is written, and
// that error is returned. The refusals of the driver are those of the port: taken, when the name holds a file.
func Put(ctx context.Context, c Client, f File, r io.Reader) error {
	if f.Size < 0 {
		return errors.New("largefile: a negative size")
	}
	// The driver has the whole file once it has f.Size bytes, and a stream that is broken off after them can still end well on its
	// side. So the last of them go only when r has ended: an r that fails leaves nothing, also at its very end.
	var after []byte // what r gave past f.Size bytes: the driver refuses the file
	ended := false
	if f.Size == 0 {
		var err error
		if after, err = atEnd(r); err != nil {
			return err
		}
		ended = true
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := c.Create(ctx)
	err := stream.Send(&largefilev1alpha1.CreateRequest{Content: &largefilev1alpha1.CreateRequest_Header{Header: &largefilev1alpha1.Header{
		Path: f.Path, Size: uint64(f.Size), Sha256: f.SHA256[:],
	}}})
	abort := func(cause error) error {
		cancel()
		_, _ = stream.CloseAndReceive()
		return cause
	}
	send := func(chunk []byte) {
		if err == nil && len(chunk) > 0 {
			err = stream.Send(&largefilev1alpha1.CreateRequest{Content: &largefilev1alpha1.CreateRequest_Chunk{Chunk: chunk}})
		}
	}
	buf := make([]byte, ChunkBytes)
	for sent := int64(0); err == nil && !ended; {
		n, rerr := r.Read(buf)
		ended = errors.Is(rerr, io.EOF)
		if rerr != nil && !ended {
			return abort(rerr)
		}
		if sent += int64(n); sent >= f.Size && !ended {
			if after, rerr = atEnd(r); rerr != nil {
				return abort(rerr)
			}
			ended = true
		}
		send(buf[:n])
	}
	send(after)
	// io.EOF of a Send says that the driver answered already: the answer says what.
	_, rerr := stream.CloseAndReceive()
	if rerr != nil {
		return rerr
	}
	if err != nil {
		return fmt.Errorf("largefile: send: %w", err)
	}
	return nil
}

// atEnd reads until r ends, and returns nothing, or gives a byte that is one too many.
func atEnd(r io.Reader) ([]byte, error) {
	one := make([]byte, 1)
	for {
		n, err := r.Read(one)
		switch {
		case err != nil && !errors.Is(err, io.EOF):
			return nil, err
		case n > 0:
			return one, nil
		case err != nil:
			return nil, nil
		}
	}
}

// Open reads a file, or a range of it: length bytes from offset, 0 for all that follow. size is that of the whole file. The reader
// fails when the stream ends before the bytes that were asked for. It does not check them against a hash: a caller that reads a
// whole file compares it with what it recorded. The reader is closed by the caller.
func Open(ctx context.Context, c Client, path string, offset, length int64) (r io.ReadCloser, size int64, err error) {
	if offset < 0 || length < 0 {
		return nil, 0, errors.New("largefile: a negative range")
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := c.Read(ctx, connect.NewRequest(&largefilev1alpha1.ReadRequest{Path: path, Offset: uint64(offset), Length: uint64(length)}))
	if err != nil {
		cancel()
		return nil, 0, err
	}
	d := &download{stream: stream, cancel: cancel}
	if !stream.Receive() {
		err := stream.Err()
		_ = d.Close()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, 0, err
	}
	s, ok := stream.Msg().GetContent().(*largefilev1alpha1.ReadResponse_Size)
	if !ok || s.Size > 1<<62 || int64(s.Size) < offset {
		_ = d.Close()
		return nil, 0, errors.New("largefile: the driver did not say the size first")
	}
	size = int64(s.Size)
	d.left = size - offset
	if length > 0 && length < d.left {
		d.left = length
	}
	return d, size, nil
}

type download struct {
	stream  *connect.ServerStreamForClient[largefilev1alpha1.ReadResponse]
	cancel  context.CancelFunc
	left    int64
	pending []byte
}

var errLong = errors.New("largefile: the driver sent more than was asked for")

func (d *download) Read(p []byte) (int, error) {
	for len(d.pending) == 0 {
		if !d.stream.Receive() {
			switch err := d.stream.Err(); {
			case err != nil:
				return 0, err
			case d.left != 0:
				return 0, io.ErrUnexpectedEOF
			}
			return 0, io.EOF
		}
		chunk := d.stream.Msg().GetChunk()
		if int64(len(chunk)) > d.left {
			return 0, errLong
		}
		d.left -= int64(len(chunk))
		d.pending = chunk
	}
	n := copy(p, d.pending)
	d.pending = d.pending[n:]
	return n, nil
}

// Close ends the download, also in the middle.
func (d *download) Close() error {
	d.cancel()
	_ = d.stream.Close()
	return nil
}

// Refused says whether err is the refusal of that reason: "taken", "absent", "digest", "locked" and the others of the port.
func Refused(err error, reason string) bool {
	got, ok := refusal.Reason(err)
	return ok && got == reason
}

// The pieces of a file (record 0093): every piece of a file has one size, and the host records the SHA-256 of each.
const (
	PieceBytes = 8 << 20 // the size of a piece of a file of up to MaxPieces pieces
	MaxPieces  = 10_000
)

// PieceSize is the size of the pieces of a file of size bytes: [PieceBytes], or for a file that would have over [MaxPieces] of them
// the smallest whole number of MiB that keeps within that.
func PieceSize(size int64) int64 {
	n := (size + MaxPieces - 1) / MaxPieces
	return max(PieceBytes, (n+(1<<20)-1)>>20<<20)
}

// Sums is what a host records of a file.
type Sums struct {
	Size       int64
	SHA256     [32]byte   // of the whole
	PieceBytes int64      // the size of every piece but the last
	Pieces     [][32]byte // the SHA-256 of each piece, in order; none for an empty file
}

// File is the file under a name.
func (s Sums) File(path string) File { return File{Path: path, Size: s.Size, SHA256: s.SHA256} }

// Hasher computes the [Sums] of a file in one pass: write the bytes as they will be stored, then call [Hasher.Sum].
type Hasher struct {
	piece       int64
	size, n     int64 // n is the bytes of the piece that is not full
	whole, part hash.Hash
	pieces      [][32]byte
}

// NewHasher makes one with pieces of piece bytes; 0 is [PieceBytes]. A host that knows the size asks [PieceSize].
func NewHasher(piece int64) *Hasher {
	if piece <= 0 {
		piece = PieceBytes
	}
	return &Hasher{piece: piece, whole: sha256.New(), part: sha256.New()}
}

// Write takes the next bytes. It never fails.
func (h *Hasher) Write(p []byte) (int, error) {
	n := len(p)
	h.whole.Write(p)
	h.size += int64(n)
	for len(p) > 0 {
		take := min(int64(len(p)), h.piece-h.n)
		h.part.Write(p[:take])
		h.n += take
		p = p[take:]
		if h.n == h.piece {
			h.pieces = append(h.pieces, [32]byte(h.part.Sum(nil)))
			h.part.Reset()
			h.n = 0
		}
	}
	return n, nil
}

// Sum is the sums of what was written so far. More may be written after it.
func (h *Hasher) Sum() Sums {
	pieces := append([][32]byte(nil), h.pieces...)
	if h.n > 0 {
		pieces = append(pieces, [32]byte(h.part.Sum(nil)))
	}
	return Sums{Size: h.size, SHA256: [32]byte(h.whole.Sum(nil)), PieceBytes: h.piece, Pieces: pieces}
}
