package socket

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"atoom.id/common/call"
)

// DefaultShutdownGrace is the ShutdownGrace of a [Config] or [TLSConfig] that sets none.
const DefaultShutdownGrace = 5 * time.Second

// shutdownGrace is the time a server gives the calls in flight, from the setting of its configuration.
func shutdownGrace(d time.Duration) (time.Duration, error) {
	switch {
	case d < 0:
		return 0, fmt.Errorf("socket: ShutdownGrace %v is negative", d)
	case d == 0:
		return DefaultShutdownGrace, nil
	}
	return d, nil
}

// Config is the configuration of one server on one socket.
type Config struct {
	// Socket is the path of the socket.
	Socket string
	// Mode is the mode of the socket file; 0 means 0600, which lets the owner connect and nobody else.
	Mode os.FileMode
	// GID, when not 0, is the group of the socket file. A socket for a caller of another uid is given a group and the mode 0660, so
	// that the members of the group, and only they, can open it; the process must be a member of the group. It changes who may open
	// the socket and nothing else: the guard still decides, from the peer's uid, who may call. The default, 0, leaves the group the
	// kernel gave.
	GID uint32
	// Allow decides who may call. The zero value admits the uid this process runs as; [AllowFunc] is the host's own rule.
	Allow Allow
	// OnRefused, when set, is told of every call the guard refuses, before the refusal is answered: for a host that audits its
	// refusals. It runs on the goroutine of the refused request, so it must not block; a host that does slow work with a refusal
	// (writes it somewhere, counts it past a rate) hands it to a goroutine of its own. The guard logs every refusal either way.
	OnRefused func(Refused)
	// DefaultDeadline, when not 0, is the deadline of a call that carries none (no Connect-Timeout-Ms or grpc-timeout header): the
	// handler's context ends after it, as a Rust server's default does. A call that carries a deadline keeps it. The default, 0,
	// gives such a call no deadline.
	DefaultDeadline time.Duration
	// ReadMaxBytes is the most bytes the server reads of one request message, on the wire and once it is decompressed: a call over it
	// is answered resource_exhausted. 0 means [DefaultReadMaxBytes] (4 MiB, as the Rust server); a block whose messages are larger
	// raises it. A negative value is refused at the start. A handler built with connect.WithReadMaxBytes keeps its own lower limit.
	ReadMaxBytes int64
	// MaxConcurrentStreams is how many streams one HTTP/2 connection has open at once: 0 means [DefaultMaxConcurrentStreams]
	// (250), as one connection often carries the calls of many people; at most 10000.
	MaxConcurrentStreams int
	// MaxReadFrameSize is the largest HTTP/2 frame the server reads: 0 means [DefaultMaxReadFrameSize] (16 KiB); at most 16 MiB - 1.
	MaxReadFrameSize int
	// AnswerTimeout is how long an answer may make no progress before its stream is ended: 0 means [DefaultAnswerTimeout]
	// (2 minutes). It is not a limit of the whole answer. The answer to a refused call has 10 seconds in all.
	AnswerTimeout time.Duration
	// ShutdownGrace is the time the calls that are running get after the context of Serve ends: no new call is taken, and a call
	// still running when the time is over has its connection closed. 0 means [DefaultShutdownGrace] (5 seconds); a negative value is
	// refused at the start. Whatever runs the program gives it a time of its own to stop (systemd's TimeoutStopSec, a pod's
	// terminationGracePeriodSeconds, the shutdown phase of AWS Lambda, which is a few seconds at most): a longer grace than that is cut
	// off from outside.
	ShutdownGrace time.Duration
	// Logger is where the guard logs a refusal; nil is slog.Default(). A program that serves several sockets gives each one a logger
	// that names it (slog.Default().With("instance", name)), so that a refusal says whose it is.
	Logger *slog.Logger
}

// logger is l, or the default logger when l is nil.
func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}

// Serve listens on cfg.Socket, serves h at path (HTTP/1.1 and HTTP/2 without TLS) and returns when ctx ends, after a graceful
// shutdown bounded by cfg.ShutdownGrace (5 seconds by default). The peer credentials of each connection are read once; every call passes the guard (cfg.Allow)
// before its handler is reached, and a call from a uid that is not admitted is answered permission_denied with the reason "caller"
// (or the reason of the host's rule, [AllowFunc]), without its message being read, and cfg.OnRefused is told of it. An admitted call
// reads at most cfg.ReadMaxBytes (4 MiB by default) of a message, compressed or not. A handler reads the caller with [PeerFromContext]. Behind the guard, [call.Inherit] gives the context of
// a handler the correlation id of the request (call.CorrelationID), and the Connect handler gives it the deadline of the caller
// (Connect-Timeout-Ms), so that a handler that calls on with its own context hands both down (docs/call-context.md).
//
// It returns an error at once when cfg.ReadMaxBytes or a limit of the connections is out of range, cfg.ShutdownGrace is negative, or
// the socket cannot be made. Its signature is the Serve of the Host
// of the key and store drivers: pass a closure around it.
func Serve(ctx context.Context, cfg Config, path string, h http.Handler) error {
	b, err := Listen(cfg)
	if err != nil {
		return err
	}
	return b.Serve(ctx, path, h)
}

// Listen makes the socket of cfg, with its group and mode, and does not serve it yet: [Bound.Serve] does, as [Serve] would. It returns
// an error when cfg.ReadMaxBytes or a limit of the connections is out of range, cfg.ShutdownGrace is negative, or the socket cannot
// be made.
func Listen(cfg Config) (*Bound, error) {
	mode := cfg.Mode
	if mode == 0 {
		mode = 0o600
	}
	limit, err := readMaxBytes(cfg.ReadMaxBytes)
	if err != nil {
		return nil, err
	}
	lim, err := newLimits(cfg.MaxConcurrentStreams, cfg.MaxReadFrameSize, cfg.AnswerTimeout, DefaultMaxConcurrentStreams)
	if err != nil {
		return nil, err
	}
	grace, err := shutdownGrace(cfg.ShutdownGrace)
	if err != nil {
		return nil, err
	}
	ln, file, err := listen(cfg.Socket, mode, cfg.GID)
	if err != nil {
		return nil, err
	}
	return &Bound{
		addr: ln.Addr(),
		serve: func(ctx context.Context, path string, h http.Handler) error {
			return serveUnix(ctx, cfg, ln, file, limit, lim, grace, path, h)
		},
		close: func() error {
			// The file first: while the listener is open, no other server takes the path.
			file.remove()
			return ln.Close()
		},
	}, nil
}

func serveUnix(ctx context.Context, cfg Config, ln net.Listener, file socketFile, limit int64, lim limits, grace time.Duration, path string, h http.Handler) error {
	mux := http.NewServeMux()
	mux.Handle(path, h)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	g := guard{allow: cfg.Allow, own: uint32(os.Geteuid()), onRefused: cfg.OnRefused, log: logger(cfg.Logger)} //nolint:gosec // a uid is non-negative
	srv := &http.Server{
		Handler:           g.middleware(newDenyHandlers(), limitBody(limit, defaultDeadline(cfg.DefaultDeadline, call.Inherit(mux)))),
		Protocols:         &protocols,
		ReadHeaderTimeout: headerTimeout,
		ConnContext: func(c context.Context, conn net.Conn) context.Context {
			return context.WithValue(c, peerKey{}, peerOf(conn))
		},
	}
	lim.apply(srv)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(newSteady(ln, logger(cfg.Logger))) }()
	defer file.remove()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
	}
	return nil
}

// defaultDeadline gives a call that carries no deadline the deadline d (none when d is 0). The Connect handler narrows the context to
// the deadline the caller sent, so a call that carries one is left as it is: a default never cuts a caller's own deadline.
//
// Reading the request of a call that has a deadline, its own or d, stops at that deadline: a message that stops half way does
// not keep the call.
func defaultDeadline(d time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var left time.Duration // 0: no deadline
		if connectTimeout, grpcTimeout := r.Header.Get("Connect-Timeout-Ms"), r.Header.Get("Grpc-Timeout"); connectTimeout != "" || grpcTimeout != "" {
			left = callTimeout(connectTimeout, grpcTimeout)
		} else if d > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			r, left = r.WithContext(ctx), d
		}
		if left > 0 && r.Body != nil && r.Body != http.NoBody {
			body := stopReading(http.NewResponseController(w), r.Body, left+readGrace)
			defer body.stop()
			// A copy: net/http keeps its own request and body.
			r = r.WithContext(r.Context())
			r.Body = body
		}
		next.ServeHTTP(w, r)
	})
}

// readGrace is how long after the deadline of a call reading its request stops: the call's context has ended by then, so the call
// is answered with deadline_exceeded.
const readGrace = 100 * time.Millisecond

// callTimeout is the time the headers of a call give it, or 0 when they give none that can be read: the Connect header, and
// without one the gRPC header.
func callTimeout(connectTimeout, grpcTimeout string) time.Duration {
	value, unit := connectTimeout, time.Millisecond
	if value == "" {
		units := map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second, 'm': time.Millisecond, 'u': time.Microsecond, 'n': time.Nanosecond}
		last := len(grpcTimeout) - 1
		if last < 1 {
			return 0
		}
		value, unit = grpcTimeout[:last], units[grpcTimeout[last]]
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || unit == 0 || n > int64(math.MaxInt64/2/unit) {
		return 0
	}
	return max(time.Duration(n)*unit, time.Nanosecond)
}

// stoppedBody is a request body whose reading stops at a time. The time is kept by a timer of its own: a deadline on an HTTP/2
// stream is a message to the connection's serve loop, which most calls do not need.
type stoppedBody struct {
	io.ReadCloser

	mu    sync.Mutex
	over  bool // the body is read, or the request is over: the writer is not to be touched again
	timer *time.Timer
}

func stopReading(rc *http.ResponseController, body io.ReadCloser, after time.Duration) *stoppedBody {
	b := &stoppedBody{ReadCloser: body}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timer = time.AfterFunc(after, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.over {
			_ = rc.SetReadDeadline(time.Unix(1, 0))
		}
	})
	return b
}

func (b *stoppedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.stop()
	}
	return n, err
}

func (b *stoppedBody) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.over = true
	b.timer.Stop()
}

// listen makes the socket. A stale socket file is replaced; a symlink, another kind of file, or a socket that a live server holds is
// refused. The socket is created under a temporary name, given its group and mode, and renamed to its path, so that it is never
// reachable with the wrong mode or group.
func listen(path string, mode os.FileMode, gid uint32) (net.Listener, socketFile, error) {
	fail := func(err error) (net.Listener, socketFile, error) { return nil, socketFile{}, err }
	fi, err := os.Lstat(path)
	switch {
	case err == nil:
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			return fail(fmt.Errorf("socket path %q is a symlink", path))
		case fi.Mode()&os.ModeSocket == 0:
			return fail(fmt.Errorf("%s exists and is not a socket", path))
		}
		c, derr := net.DialTimeout("unix", path, time.Second)
		if derr == nil {
			_ = c.Close()
			return fail(fmt.Errorf("%s is in use", path))
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(fmt.Errorf("remove the stale socket: %w", err))
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fail(fmt.Errorf("socket path %q: %w", path, err))
	}

	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fail(err)
	}
	tmp := path + ".tmp-" + hex.EncodeToString(rnd[:])
	ln, err := net.Listen("unix", tmp)
	if err != nil {
		return fail(err)
	}
	ul := ln.(*net.UnixListener)
	ul.SetUnlinkOnClose(false)
	if gid != 0 {
		// The group is set before the mode, and both before the final name, so that the socket is never reachable by a group that was
		// not asked for.
		if err := os.Chown(tmp, -1, int(gid)); err != nil {
			_ = ul.Close()
			_ = os.Remove(tmp)
			return fail(fmt.Errorf("set the socket group: %w", err))
		}
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = ul.Close()
		_ = os.Remove(tmp)
		return fail(fmt.Errorf("set the socket mode: %w", err))
	}
	// Looked at under the temporary name, where nobody else puts a file; the rename changes neither the file nor its time.
	made, err := os.Lstat(tmp)
	if err != nil {
		_ = ul.Close()
		_ = os.Remove(tmp)
		return fail(fmt.Errorf("look at the socket: %w", err))
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = ul.Close()
		_ = os.Remove(tmp)
		return fail(fmt.Errorf("put the socket in place: %w", err))
	}
	return ln, socketFile{path: path, made: made}, nil
}
