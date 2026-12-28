// Package receiver takes files from other machines and lets each add only (record 0089): the blob port of atoom,
// atoom.blob.v1alpha1.BlobService, over a directory, on the network listener of atoom.id/socket. The Go module is atoom.id/blob/receiver.
//
//   - A machine proves itself with its certificate, whose one SPIFFE ID is spiffe://<trust-domain>/host/<name> (socket/spiffe,
//     FormHost), and writes below the directory <name> of the root. It names no directory itself: a path is always below its own.
//   - Only Create is served. Put, Get and List are permission_denied / rule, for every path: a stolen machine reads nothing back.
//   - A new file is on the disk before the answer, which carries the SHA-384 of its bytes in lower-case hex, as the drivers of the
//     port answer it. The same name with the same bytes is already_exists / taken. The same name with other bytes is
//     failed_precondition / differs: a sender that looks only at the code never counts it as copied.
//   - Nothing is deleted or written over. A disk that fails, or is full, is unavailable / engine.
//   - A log line holds the machine's name and sizes, never a path or a file's content.
//
// The files are read on the receiver's own machine, from the directory: with atoom.id/blob/copies, or with blob-fsreadonly.
package receiver

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"connectrpc.com/connect"

	blobv1alpha1 "atoom.id/blob/gen/atoom/blob/v1alpha1"
	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/socket"
)

// The bounds of a path, as for every blob driver (blob/docs/blob-port.md). They hold for the path as it is stored, with the machine's
// directory in front, so that every file the receiver takes can be read with the port.
const (
	pathMax    = 1024
	segmentMax = 255
	depthMax   = 32
)

// Options are what the receiver needs.
type Options struct {
	// Root is the directory the receiver owns: of this process's user, with a mode no wider than 0750. Required.
	Root string
	// Logger receives every line the receiver writes. nil means slog.Default(), read at each line.
	Logger *slog.Logger
}

// Service is the receiver: the BlobService of the machines that send.
type Service struct {
	blobv1alpha1connect.UnimplementedBlobServiceHandler
	disk   disk
	logger *slog.Logger
}

var _ blobv1alpha1connect.BlobServiceHandler = (*Service)(nil)

// New checks and opens the root. Close gives it up.
func New(o Options) (*Service, error) {
	if o.Root == "" {
		return nil, errors.New("receiver: Options.Root is required")
	}
	d, err := openDisk(o.Root)
	if err != nil {
		return nil, errors.Join(errors.New("receiver: the root cannot be served"), err)
	}
	return &Service{disk: d, logger: o.Logger}, nil
}

// Close closes the root.
func (s *Service) Close() error { return s.disk.root.Close() }

// Handler returns the Connect handler. It serves only behind a listener that says who calls ([socket.ServeTLS] with a verifier of
// machines and [Service.Allow]): a call with no machine is refused.
func (s *Service) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return blobv1alpha1connect.NewBlobServiceHandler(s, codec.HandlerOptions(opts...)...)
}

// Allow is the rule of the listener: a machine may call Create. It refuses the other calls of the port with "rule" before their
// message is read, and a caller that is not a machine with "caller".
func (s *Service) Allow() socket.Allow {
	return socket.AllowCaller(func(c socket.Caller, procedure string) string {
		if c.Kind != socket.CallerWorkload || c.Workload.Host == "" {
			return socket.ReasonCaller
		}
		switch procedure {
		case blobv1alpha1connect.BlobServicePutProcedure, blobv1alpha1connect.BlobServiceGetProcedure,
			blobv1alpha1connect.BlobServiceListProcedure:
			return "rule"
		}
		return ""
	})
}

func (s *Service) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// validPath says whether p is a path of the contract.
func validPath(p string) bool {
	if len(p) > pathMax || strings.Count(p, "/") >= depthMax {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s == "" || strings.HasPrefix(s, ".") || len(s) > segmentMax || strings.ContainsRune(s, 0) {
			return false
		}
	}
	return true
}

// Create takes a file of the calling machine.
func (s *Service) Create(ctx context.Context, req *connect.Request[blobv1alpha1.CreateRequest]) (*connect.Response[blobv1alpha1.CreateResponse], error) {
	c, ok := socket.CallerFromContext(ctx)
	// The name is a directory's: the verifier admits letters, digits and "-" only, and a host with another authenticator is held to a
	// single segment of a path here.
	machine := c.Workload.Host
	if !ok || c.Kind != socket.CallerWorkload || !validPath(machine) || strings.Contains(machine, "/") {
		return nil, refusal.New(connect.CodePermissionDenied, socket.ReasonCaller, "")
	}
	path, data := req.Msg.GetPath(), req.Msg.GetData()
	full := machine + "/" + path
	if !validPath(path) || !validPath(full) {
		return nil, refusal.New(connect.CodeInvalidArgument, "path", "path")
	}
	switch err := s.disk.create(full, data); {
	case err == nil:
		s.log().Info("receiver: a file arrived", "machine", machine, "bytes", len(data))
		sum := sha512.Sum384(data)
		return connect.NewResponse(&blobv1alpha1.CreateResponse{Etag: hex.EncodeToString(sum[:])}), nil
	case errors.Is(err, errTaken):
		s.log().Info("receiver: a file is there already", "machine", machine, "bytes", len(data))
		return nil, refusal.New(connect.CodeAlreadyExists, "taken", "path")
	case errors.Is(err, errDiffers):
		s.log().Warn("receiver: a name is there with other bytes", "machine", machine, "bytes", len(data))
		return nil, refusal.New(connect.CodeFailedPrecondition, "differs", "path")
	case errors.Is(err, errPath):
		return nil, refusal.New(connect.CodeInvalidArgument, "path", "path")
	default:
		s.log().Error("receiver: the disk failed", "machine", machine, "err", cause(err))
		return nil, refusal.New(connect.CodeUnavailable, "engine", "")
	}
}

// cause is the error without the path of the file it was about.
func cause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	return err
}

// refused is the answer to every call but Create, whatever the path.
func refused() error { return refusal.New(connect.CodePermissionDenied, "rule", "") }

// Put is refused.
func (s *Service) Put(context.Context, *connect.Request[blobv1alpha1.PutRequest]) (*connect.Response[blobv1alpha1.PutResponse], error) {
	return nil, refused()
}

// Get is refused.
func (s *Service) Get(context.Context, *connect.Request[blobv1alpha1.BlobGetRequest]) (*connect.Response[blobv1alpha1.BlobGetResponse], error) {
	return nil, refused()
}

// List is refused.
func (s *Service) List(context.Context, *connect.Request[blobv1alpha1.BlobListRequest]) (*connect.Response[blobv1alpha1.BlobListResponse], error) {
	return nil, refused()
}
