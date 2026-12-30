package largefile

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"

	"connectrpc.com/connect"

	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// The upload in pieces (record 0093, section 4; docs/parts-design.md): the driver's side.

// TokenMax is the longest token of an upload.
const TokenMax = 2048

// PieceLimits are the bounds of an upload in pieces. The zero value says that there is none.
type PieceLimits struct {
	Min, Max int64 // of the size of every piece but the last
	Count    int   // the most pieces of one file
	File     int64 // the largest file
}

// Held is a piece that a store holds.
type Held struct {
	Number int // from 1
	SHA256 [32]byte
}

// Uploader is a store that takes a file in pieces. A [Backend] that is one too is served with Begin, Part, Commit and Abort; the
// service has checked every path, size and number against [Uploader.PieceLimits] before it is asked. No call of an Uploader
// replaces or removes a file.
type Uploader interface {
	PieceLimits() PieceLimits
	// Begin goes on with the upload of token when the store holds one of exactly this file and piece size, else it starts one. It
	// answers [ErrTaken] when the name holds a file.
	Begin(ctx context.Context, f File, pieceBytes int64, token []byte) (next []byte, held []Held, err error)
	// Part keeps one piece. body gives size bytes of the hash sum and then io.EOF, or it gives an error before its last byte: then
	// the piece is not held. It reads body to its end. [ErrNoUpload] says that the token names no upload of path, and [ErrDigest]
	// that the number and the size are not a piece of it.
	Part(ctx context.Context, path string, token []byte, number int, size int64, sum [32]byte, body io.Reader) error
	// Commit gives the file its name when the pieces held are exactly these and the name is free, else [ErrDigest] or [ErrTaken].
	// whole says that the store itself has checked the SHA-256 of the whole file.
	Commit(ctx context.Context, path string, token []byte, pieces [][32]byte) (whole bool, err error)
	// Abort ends an upload. No such upload is no error.
	Abort(ctx context.Context, path string, token []byte) error
}

// ErrNoUpload says that a token names no upload.
var ErrNoUpload = errors.New("largefile: the token names no upload")

// uploader is the store of the service as an [Uploader], or the answer that it is none.
func (s *service) uploader() (Uploader, PieceLimits, error) {
	if u, ok := s.b.(Uploader); ok {
		if l := u.PieceLimits(); l.Count > 0 {
			return u, l, nil
		}
	}
	return nil, PieceLimits{}, connect.NewError(connect.CodeUnimplemented, errors.New("this driver has no upload in pieces"))
}

func noToken() error { return refused(connect.CodeNotFound, "absent", "token") }

// upload is the refusal for an error of an [Uploader].
func (s *service) uploadError(ctx context.Context, call string, err error) error {
	if errors.Is(err, ErrNoUpload) {
		return noToken()
	}
	return s.refusalOf(ctx, call, err)
}

func checkToken(path string, token []byte) error {
	switch {
	case !ValidPath(path):
		return refused(connect.CodeInvalidArgument, "path", "path")
	case len(token) == 0 || len(token) > TokenMax:
		return noToken()
	}
	return nil
}

func (s *service) Begin(ctx context.Context, req *connect.Request[largefilev1alpha1.BeginRequest]) (*connect.Response[largefilev1alpha1.BeginResponse], error) {
	u, l, err := s.uploader()
	if err != nil {
		return nil, err
	}
	m := req.Msg
	size, piece := m.GetSize(), m.GetPieceBytes()
	switch {
	case !ValidPath(m.GetPath()):
		return nil, refused(connect.CodeInvalidArgument, "path", "path")
	case len(m.GetSha256()) != sha256.Size:
		return nil, refused(connect.CodeInvalidArgument, "schema", "sha256")
	case len(m.GetToken()) > TokenMax:
		return nil, refused(connect.CodeInvalidArgument, "schema", "token")
	case size == 0 || size > uint64(l.File): //nolint:gosec // not negative
		return nil, refused(connect.CodeInvalidArgument, "bound", "size")
	case piece < uint64(l.Min) || piece > uint64(l.Max) || (size-1)/piece >= uint64(l.Count): //nolint:gosec // not negative
		return nil, refused(connect.CodeInvalidArgument, "bound", "piece_bytes")
	}
	f := File{Path: m.GetPath(), Size: int64(size), SHA256: [32]byte(m.GetSha256())} //nolint:gosec // bounded above
	token, held, err := u.Begin(ctx, f, int64(piece), m.GetToken())                  //nolint:gosec // bounded above
	if err != nil {
		return nil, s.uploadError(ctx, "Begin", err)
	}
	res := &largefilev1alpha1.BeginResponse{Token: token, Held: make([]*largefilev1alpha1.Piece, 0, len(held))}
	for _, h := range held {
		res.Held = append(res.Held, &largefilev1alpha1.Piece{Number: uint32(h.Number), Sha256: h.SHA256[:]}) //nolint:gosec // at most Count
	}
	return connect.NewResponse(res), nil
}

func (s *service) Part(ctx context.Context, stream *connect.ClientStream[largefilev1alpha1.PartRequest]) (*connect.Response[largefilev1alpha1.PartResponse], error) {
	u, l, err := s.uploader()
	if err != nil {
		return nil, err
	}
	if !stream.Receive() {
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, refused(connect.CodeInvalidArgument, "schema", "header")
	}
	h := stream.Msg().GetHeader()
	if h == nil {
		return nil, refused(connect.CodeInvalidArgument, "schema", "header")
	}
	path, token := h.GetPath(), append([]byte(nil), h.GetToken()...)
	if err := checkToken(path, token); err != nil {
		return nil, err
	}
	switch {
	case len(h.GetSha256()) != sha256.Size:
		return nil, refused(connect.CodeInvalidArgument, "schema", "header.sha256")
	case h.GetNumber() == 0 || uint64(h.GetNumber()) > uint64(l.Count): //nolint:gosec // not negative
		return nil, refused(connect.CodeInvalidArgument, "bound", "header.number")
	case h.GetSize() == 0 || h.GetSize() > uint64(l.Max): //nolint:gosec // not negative
		return nil, refused(connect.CodeInvalidArgument, "bound", "header.size")
	}
	number, size, sum := int(h.GetNumber()), int64(h.GetSize()), [32]byte(h.GetSha256()) //nolint:gosec // bounded above
	body := newBody(File{Path: path, Size: size, SHA256: sum}, func() ([]byte, error) {
		if !stream.Receive() {
			if err := stream.Err(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		c, ok := stream.Msg().GetContent().(*largefilev1alpha1.PartRequest_Chunk)
		if !ok {
			return nil, refused(connect.CodeInvalidArgument, "schema", "chunk")
		}
		return c.Chunk, nil
	})
	err = u.Part(ctx, path, token, number, size, sum, body)
	read, broke := body.close()
	switch {
	case broke != nil:
		return nil, broke
	case err != nil:
		return nil, s.uploadError(ctx, "Part", err)
	case !read:
		return nil, s.refusalOf(ctx, "Part", errUnread)
	}
	return connect.NewResponse(&largefilev1alpha1.PartResponse{}), nil
}

func (s *service) Commit(ctx context.Context, req *connect.Request[largefilev1alpha1.CommitRequest]) (*connect.Response[largefilev1alpha1.CommitResponse], error) {
	u, l, err := s.uploader()
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if err := checkToken(m.GetPath(), m.GetToken()); err != nil {
		return nil, err
	}
	if len(m.GetPieces()) == 0 || len(m.GetPieces()) > l.Count {
		return nil, refused(connect.CodeInvalidArgument, "bound", "pieces")
	}
	pieces := make([][32]byte, len(m.GetPieces()))
	for i, p := range m.GetPieces() {
		if len(p) != sha256.Size {
			return nil, refused(connect.CodeInvalidArgument, "schema", "pieces")
		}
		pieces[i] = [32]byte(p)
	}
	whole, err := u.Commit(ctx, m.GetPath(), m.GetToken(), pieces)
	if err != nil {
		return nil, s.uploadError(ctx, "Commit", err)
	}
	res := &largefilev1alpha1.CommitResponse{Checked: largefilev1alpha1.Checked_CHECKED_PIECES}
	if whole {
		res.Checked = largefilev1alpha1.Checked_CHECKED_WHOLE
	}
	return connect.NewResponse(res), nil
}

func (s *service) Abort(ctx context.Context, req *connect.Request[largefilev1alpha1.AbortRequest]) (*connect.Response[largefilev1alpha1.AbortResponse], error) {
	u, _, err := s.uploader()
	if err != nil {
		return nil, err
	}
	if !ValidPath(req.Msg.GetPath()) {
		return nil, refused(connect.CodeInvalidArgument, "path", "path")
	}
	if t := req.Msg.GetToken(); len(t) > 0 && len(t) <= TokenMax {
		if err := u.Abort(ctx, req.Msg.GetPath(), t); err != nil && !errors.Is(err, ErrNoUpload) {
			return nil, s.uploadError(ctx, "Abort", err)
		}
	}
	return connect.NewResponse(&largefilev1alpha1.AbortResponse{}), nil
}
