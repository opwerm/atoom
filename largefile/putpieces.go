package largefile

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"

	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// PiecesOptions are what [PutPieces] may be given; the zero value is a new upload.
type PiecesOptions struct {
	// Token is that of an upload to go on with; empty starts one.
	Token []byte
	// Begun, when set, is told the token after Begin and before the first piece, so that a host keeps it. An error of it ends the
	// call, and nothing is aborted.
	Begun func(ctx context.Context, token []byte) error
	// BeforeCommit, when set, is asked after every byte was checked and just before Commit. An error of it ends the call, and the
	// pieces stay for the next one.
	BeforeCommit func(ctx context.Context) error
}

// abortTime bounds the Abort of a source that changed.
const abortTime = 10 * time.Second

// PutPieces sends the file path, whose bytes r gives from the start, in the pieces of s, over an upload that can go on after a
// break (record 0093, section 4). It reads all of r, also the pieces that the store holds already, and checks each piece against
// s and the whole against s.SHA256 before Commit: a source that does not fit is an Abort and [ErrDigest]. A source or a store
// that fails leaves the upload, for the next call with its token. One chunk of [ChunkBytes] is in memory.
//
// The refusals are those of the port: taken when the name holds a file, and absent with a token that the driver does not know
// any more: then the next call is made with none. whole says that the store itself has checked the SHA-256 of the whole file.
func PutPieces(ctx context.Context, c Client, path string, s Sums, r io.Reader, o PiecesOptions) (whole bool, err error) {
	if err := s.fit(); err != nil {
		return false, err
	}
	begun, err := c.Begin(ctx, connect.NewRequest(&largefilev1alpha1.BeginRequest{
		Path: path, Size: uint64(s.Size), Sha256: s.SHA256[:], PieceBytes: uint64(s.PieceBytes), Token: o.Token, //nolint:gosec // sizes
	}))
	if err != nil {
		return false, err
	}
	token := begun.Msg.GetToken()
	if o.Begun != nil {
		if err := o.Begun(ctx, token); err != nil {
			return false, fmt.Errorf("largefile: keep the token: %w", err)
		}
	}
	held := map[int]bool{}
	for _, p := range begun.Msg.GetHeld() {
		i := int(p.GetNumber()) - 1
		if i >= 0 && i < len(s.Pieces) && len(p.GetSha256()) == sha256.Size && [32]byte(p.GetSha256()) == s.Pieces[i] {
			held[i] = true
		}
	}
	abort := func() error {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTime)
		defer cancel()
		_, aerr := c.Abort(actx, connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: path, Token: token}))
		return errors.Join(fmt.Errorf("largefile: the source does not fit its sums: %w", ErrDigest), aerr)
	}
	all := sha256.New()
	buf := make([]byte, ChunkBytes)
	for i, sum := range s.Pieces {
		size := min(s.PieceBytes, s.Size-int64(i)*s.PieceBytes)
		var send func([]byte) error
		var done func() error
		cancel := context.CancelFunc(func() {})
		if held[i] {
			send, done = func([]byte) error { return nil }, func() error { return nil }
		} else {
			var pctx context.Context
			pctx, cancel = context.WithCancel(ctx)
			stream := c.Part(pctx)
			failed := stream.Send(&largefilev1alpha1.PartRequest{Content: &largefilev1alpha1.PartRequest_Header{Header: &largefilev1alpha1.PartHeader{
				Path: path, Token: token, Number: uint32(i + 1), Size: uint64(size), Sha256: sum[:], //nolint:gosec // bounded by fit
			}}})
			send = func(chunk []byte) error {
				if failed == nil {
					failed = stream.Send(&largefilev1alpha1.PartRequest{Content: &largefilev1alpha1.PartRequest_Chunk{Chunk: chunk}})
				}
				return nil
			}
			done = func() error {
				if _, err := stream.CloseAndReceive(); err != nil {
					return err
				}
				if failed != nil {
					return fmt.Errorf("largefile: send: %w", failed)
				}
				return nil
			}
		}
		piece := sha256.New()
		for left := size; left > 0; {
			n, rerr := r.Read(buf[:min(left, int64(len(buf)))])
			piece.Write(buf[:n])
			all.Write(buf[:n])
			left -= int64(n)
			if n > 0 {
				_ = send(buf[:n])
			}
			switch {
			case errors.Is(rerr, io.EOF) && left > 0:
				// The driver answers that the piece is short, and so has let go of the upload when the Abort comes.
				_ = done()
				cancel()
				return false, abort()
			case rerr != nil && !errors.Is(rerr, io.EOF):
				cancel()
				return false, rerr
			}
		}
		if [32]byte(piece.Sum(nil)) != sum {
			_ = done() // the driver refuses the piece, and has let go of the upload when the Abort comes
			cancel()
			return false, abort()
		}
		err := done()
		cancel()
		if err != nil {
			return false, err
		}
	}
	extra, rerr := atEnd(r)
	switch {
	case rerr != nil:
		return false, rerr
	case extra != nil || [32]byte(all.Sum(nil)) != s.SHA256:
		return false, abort()
	}
	if o.BeforeCommit != nil {
		if err := o.BeforeCommit(ctx); err != nil {
			return false, err
		}
	}
	list := make([][]byte, len(s.Pieces))
	for i := range s.Pieces {
		list[i] = s.Pieces[i][:]
	}
	res, err := c.Commit(ctx, connect.NewRequest(&largefilev1alpha1.CommitRequest{Path: path, Token: token, Pieces: list}))
	if err != nil {
		return false, err
	}
	return res.Msg.GetChecked() == largefilev1alpha1.Checked_CHECKED_WHOLE, nil
}

// fit says whether the sums can be sent in pieces.
func (s Sums) fit() error {
	if s.Size <= 0 || s.PieceBytes <= 0 || int64(len(s.Pieces)) != (s.Size-1)/s.PieceBytes+1 {
		return errors.New("largefile: the sums have no pieces of the file")
	}
	return nil
}
