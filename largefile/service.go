package largefile

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"syscall"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
)

// The sizes of the port.
const (
	// ChunkBytes is the size of a chunk that the library and the service send.
	ChunkBytes = 1 << 20
	// ReadMaxBytes is the most bytes of one message of a request that the handler reads, also once decompressed.
	ReadMaxBytes = 4 << 20
	// DefaultPage is the size of a page of List when the caller asks for 0.
	DefaultPage = 1000
	// PageMax is the largest page of List; a larger page size is taken as this.
	PageMax = 10_000

	// tokenMax is the longest page token.
	tokenMax = 2 * PathMax
)

// File is what a host says of a file before it sends it.
type File struct {
	Path   string
	Size   int64    // of the bytes as they are stored
	SHA256 [32]byte // of those bytes
}

// Info is what a store knows of one file.
type Info struct {
	Path string
	Size int64
	Time time.Time // when the store got the file; zero when it does not say
	// SHA256 is the hash the store itself has checked, when it keeps one; else nil. Only [Backend.Stat] sets it.
	SHA256 *[32]byte
}

// Backend is a store that a driver serves through [NewHandler]. The service has checked every path, size and range before a
// Backend is asked. An error that is none of the errors below is a failure of the store: its text reaches nobody, and the log has
// only its kind (a Backend's error says more with a method LogCause() string, which must hold no path and no value).
type Backend interface {
	// MaxFileBytes is the largest file of one Create.
	MaxFileBytes() int64
	// Create writes the file when the name is free, else [ErrTaken]. body gives f.Size bytes of the hash f.SHA256 and then
	// io.EOF, or it gives an error before its last byte: then Create keeps nothing and returns an error. It reads body to its end
	// before the file gets its name. Of any number of callers for one name exactly one wins, and nothing is ever replaced.
	Create(ctx context.Context, f File, body io.Reader) error
	// Open reads a file from offset: length bytes, 0 for all that follow, and no more than there are. size is that of the whole
	// file. With an offset at or past the end there are no bytes, and that is no error. [ErrAbsent] says there is no file.
	Open(ctx context.Context, path string, offset, length int64) (body io.ReadCloser, size int64, err error)
	// Stat says what the store knows of a file, or [ErrAbsent].
	Stat(ctx context.Context, path string) (Info, error)
	// List answers one page of at most size files whose paths start with prefix, in byte order from page to page. token is "" or
	// what the last page said; next is "" after the last page.
	List(ctx context.Context, prefix, token string, size int) (page []Info, next string, err error)
}

// What a [Backend] answers. A Backend wraps them, or returns them as they are.
var (
	ErrAbsent = errors.New("largefile: no such file")
	ErrTaken  = errors.New("largefile: the name holds a file")
	ErrDenied = errors.New("largefile: the store does not allow it")
	ErrPath   = errors.New("largefile: the store cannot hold this path")
	ErrDigest = errors.New("largefile: the bytes do not have the size and the hash that were said")
	ErrLocked = errors.New("largefile: a lock of the store holds the file")
)

// Deleter is a store that can delete. A driver serves it through [NewDeleteHandler], by a call of its own: no handler of
// [NewHandler] ever deletes, whatever its Backend can do.
type Deleter interface {
	// Delete deletes the file. nil says that its bytes are gone, or were not there ([ErrAbsent] says the same). [ErrLocked] says
	// that a lock is proven to hold it, and [ErrDenied] that the store does not allow it for another reason, or for one that is not
	// known. A Deleter never removes anything that path does not name, and never passes a lock.
	Delete(ctx context.Context, path string) error
}

// Options are the settings of the service of one driver.
type Options struct {
	Limits Limits
	// Logger receives every line of the service. nil means slog.Default(), read at each line. A line never holds a path, a value
	// of a request or the text of a backend.
	Logger *slog.Logger
}

// NewHandler returns the path and the handler of a driver: the service of the port over b, with the codecs that echo nothing,
// nothing compressed, at most [ReadMaxBytes] of a message unless an option of the host's says otherwise, and the bounds of
// [Limits]. Every driver serves itself through it.
func NewHandler(b Backend, o Options, opts ...connect.HandlerOption) (string, http.Handler) {
	own := []connect.HandlerOption{connect.WithReadMaxBytes(ReadMaxBytes), connect.WithCompression("gzip", nil, nil)}
	path, h := largefilev1alpha1connect.NewLargeFileServiceHandler(&service{b: b, logger: o.Logger}, codec.HandlerOptions(append(own, opts...)...)...)
	return path, limit(o.Limits, h)
}

// NewDeleteHandler returns the path and the handler of the delete service over d, with the codecs that echo nothing, nothing
// compressed and at most [ReadMaxBytes] of a message. It is a second service on a path of its own: a host that does not mount it
// cannot delete. Of the options only the Logger is used.
func NewDeleteHandler(d Deleter, o Options, opts ...connect.HandlerOption) (string, http.Handler) {
	own := []connect.HandlerOption{connect.WithReadMaxBytes(ReadMaxBytes), connect.WithCompression("gzip", nil, nil)}
	s := &deleteService{d: d, service: service{logger: o.Logger}}
	return largefilev1alpha1connect.NewLargeFileDeleteServiceHandler(s, codec.HandlerOptions(append(own, opts...)...)...)
}

type service struct {
	b      Backend
	logger *slog.Logger
}

// deleteService shares the refusals and the log of [service], and nothing of its calls.
type deleteService struct {
	service service
	d       Deleter
}

var _ largefilev1alpha1connect.LargeFileDeleteServiceHandler = (*deleteService)(nil)

func (s *deleteService) Delete(ctx context.Context, req *connect.Request[largefilev1alpha1.DeleteRequest]) (*connect.Response[largefilev1alpha1.DeleteResponse], error) {
	if !ValidPath(req.Msg.GetPath()) {
		return nil, refused(connect.CodeInvalidArgument, "path", "path")
	}
	if err := s.d.Delete(ctx, req.Msg.GetPath()); err != nil && !errors.Is(err, ErrAbsent) {
		return nil, s.service.refusalOf(ctx, "Delete", err)
	}
	return connect.NewResponse(&largefilev1alpha1.DeleteResponse{}), nil
}

var _ largefilev1alpha1connect.LargeFileServiceHandler = (*service)(nil)

func refused(code connect.Code, reason, field string) *connect.Error {
	return refusal.New(code, reason, field)
}

// Cause is what a log line says of an error: its kind, never its text, which can hold a path or what a backend answered.
func Cause(err error) string {
	var own interface{ LogCause() string }
	if errors.As(err, &own) {
		return own.LogCause()
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error() // a fixed text of the system
	}
	return fmt.Sprintf("%T", err)
}

// refusalOf is the answer for an error of the backend.
func (s *service) refusalOf(ctx context.Context, call string, err error) error {
	switch {
	case errors.Is(err, ErrAbsent):
		return refused(connect.CodeNotFound, "absent", "path")
	case errors.Is(err, ErrTaken):
		return refused(connect.CodeAlreadyExists, "taken", "path")
	case errors.Is(err, ErrPath):
		return refused(connect.CodeInvalidArgument, "path", "path")
	case errors.Is(err, ErrDigest):
		return digest()
	case errors.Is(err, ErrLocked):
		return refused(connect.CodeFailedPrecondition, "locked", "path")
	}
	// A call that the caller gave up is not a failure of the store.
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("the call was ended"))
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the call took too long"))
	}
	log := s.logger
	if log == nil {
		log = slog.Default()
	}
	log.Error("large file store failed", "call", call, "cause", Cause(err))
	if errors.Is(err, ErrDenied) {
		return refused(connect.CodePermissionDenied, "rule", "")
	}
	return refused(connect.CodeUnavailable, "engine", "")
}

func (s *service) Capabilities(context.Context, *connect.Request[largefilev1alpha1.CapabilitiesRequest]) (*connect.Response[largefilev1alpha1.CapabilitiesResponse], error) {
	res := &largefilev1alpha1.CapabilitiesResponse{MaxFileBytes: uint64(s.b.MaxFileBytes())} //nolint:gosec // not negative
	if _, l, err := s.uploader(); err == nil {
		res.MinPieceBytes, res.MaxPieceBytes = uint64(l.Min), uint64(l.Max)                   //nolint:gosec // not negative
		res.MaxPieces, res.MaxUploadBytes, res.Resume = uint32(l.Count), uint64(l.File), true //nolint:gosec // not negative
	}
	return connect.NewResponse(res), nil
}

// header reads and judges the first message of Create.
func (s *service) header(stream *connect.ClientStream[largefilev1alpha1.CreateRequest]) (File, error) {
	var f File
	if !stream.Receive() {
		if err := stream.Err(); err != nil {
			return f, err
		}
		return f, refused(connect.CodeInvalidArgument, "schema", "header")
	}
	h := stream.Msg().GetHeader()
	switch {
	case h == nil:
		return f, refused(connect.CodeInvalidArgument, "schema", "header")
	case !ValidPath(h.GetPath()):
		return f, refused(connect.CodeInvalidArgument, "path", "header.path")
	case len(h.GetSha256()) != sha256.Size:
		return f, refused(connect.CodeInvalidArgument, "schema", "header.sha256")
	case h.GetSize() > uint64(s.b.MaxFileBytes()): //nolint:gosec // not negative
		return f, refused(connect.CodeInvalidArgument, "bound", "header.size")
	}
	return File{Path: h.GetPath(), Size: int64(h.GetSize()), SHA256: [32]byte(h.GetSha256())}, nil //nolint:gosec // bounded above
}

func (s *service) Create(ctx context.Context, stream *connect.ClientStream[largefilev1alpha1.CreateRequest]) (*connect.Response[largefilev1alpha1.CreateResponse], error) {
	f, err := s.header(stream)
	if err != nil {
		return nil, err
	}
	body := newBody(f, func() ([]byte, error) {
		if !stream.Receive() {
			if err := stream.Err(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		c, ok := stream.Msg().GetContent().(*largefilev1alpha1.CreateRequest_Chunk)
		if !ok {
			return nil, refused(connect.CodeInvalidArgument, "schema", "chunk")
		}
		return c.Chunk, nil
	})
	if f.Size == 0 {
		// A driver's client may not read a body of no bytes at all, so it is checked here.
		if _, err := body.Read(nil); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
	}
	err = s.b.Create(ctx, f, body)
	read, broke := body.close()
	switch {
	case broke != nil:
		return nil, broke // the stream was refused or broke, and that is why the driver failed
	case err != nil:
		return nil, s.refusalOf(ctx, "Create", err)
	case !read:
		return nil, s.refusalOf(ctx, "Create", errUnread)
	}
	return connect.NewResponse(&largefilev1alpha1.CreateResponse{}), nil
}

var errUnread = errors.New("largefile: the driver did not read the file to its end")

var errShort = errors.New("largefile: the driver gave fewer bytes than the file has")

func (s *service) Read(ctx context.Context, req *connect.Request[largefilev1alpha1.ReadRequest], stream *connect.ServerStream[largefilev1alpha1.ReadResponse]) error {
	m := req.Msg
	switch {
	case !ValidPath(m.GetPath()):
		return refused(connect.CodeInvalidArgument, "path", "path")
	case m.GetOffset() > math.MaxInt64:
		return refused(connect.CodeOutOfRange, "bound", "offset")
	}
	offset, length := int64(m.GetOffset()), int64(0) //nolint:gosec // bounded above
	if m.GetLength() <= math.MaxInt64 {
		length = int64(m.GetLength()) //nolint:gosec // bounded here
	}
	r, size, err := s.b.Open(ctx, m.GetPath(), offset, length)
	if err != nil {
		return s.refusalOf(ctx, "Read", err)
	}
	defer func() { _ = r.Close() }()
	if offset > size {
		return refused(connect.CodeOutOfRange, "bound", "offset")
	}
	if err := stream.Send(&largefilev1alpha1.ReadResponse{Content: &largefilev1alpha1.ReadResponse_Size{Size: uint64(size)}}); err != nil { //nolint:gosec // a size
		return err
	}
	left := size - offset
	if length > 0 && length < left {
		left = length
	}
	buf := make([]byte, min(left, ChunkBytes))
	for left > 0 {
		n, err := io.ReadFull(r, buf[:min(left, ChunkBytes)])
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = errShort
			}
			return s.refusalOf(ctx, "Read", err)
		}
		if err := stream.Send(&largefilev1alpha1.ReadResponse{Content: &largefilev1alpha1.ReadResponse_Chunk{Chunk: buf[:n]}}); err != nil {
			return err
		}
		left -= int64(n)
	}
	return nil
}

// millis is the time of the contract: 0 for a time that is not known.
func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func (s *service) Stat(ctx context.Context, req *connect.Request[largefilev1alpha1.StatRequest]) (*connect.Response[largefilev1alpha1.StatResponse], error) {
	if !ValidPath(req.Msg.GetPath()) {
		return nil, refused(connect.CodeInvalidArgument, "path", "path")
	}
	i, err := s.b.Stat(ctx, req.Msg.GetPath())
	if err != nil {
		return nil, s.refusalOf(ctx, "Stat", err)
	}
	res := &largefilev1alpha1.StatResponse{Size: uint64(i.Size), TimeMs: millis(i.Time)} //nolint:gosec // a size
	if i.SHA256 != nil {
		res.Sha256 = i.SHA256[:]
	}
	return connect.NewResponse(res), nil
}

func (s *service) List(ctx context.Context, req *connect.Request[largefilev1alpha1.ListRequest]) (*connect.Response[largefilev1alpha1.ListResponse], error) {
	m := req.Msg
	switch {
	case !ValidPrefix(m.GetPrefix()):
		return nil, refused(connect.CodeInvalidArgument, "path", "prefix")
	case len(m.GetPageToken()) > tokenMax:
		return nil, refused(connect.CodeInvalidArgument, "path", "page_token")
	}
	size := int(min(m.GetPageSize(), PageMax))
	if size == 0 {
		size = DefaultPage
	}
	page, next, err := s.b.List(ctx, m.GetPrefix(), m.GetPageToken(), size)
	if errors.Is(err, ErrPath) {
		return nil, refused(connect.CodeInvalidArgument, "path", "page_token")
	}
	if err != nil {
		return nil, s.refusalOf(ctx, "List", err)
	}
	res := &largefilev1alpha1.ListResponse{NextPageToken: next, Files: make([]*largefilev1alpha1.Entry, 0, len(page))}
	for _, i := range page {
		res.Files = append(res.Files, &largefilev1alpha1.Entry{Path: i.Path, Size: uint64(i.Size), TimeMs: millis(i.Time)}) //nolint:gosec // a size
	}
	return connect.NewResponse(res), nil
}
