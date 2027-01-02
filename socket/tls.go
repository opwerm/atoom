package socket

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/refusal"
)

// maxHeaderBytes bounds the header of a request on the network listener: a token of at most 16 KiB, with room.
const maxHeaderBytes = 32 << 10

// headerTimeout is the time the head of a request over HTTP/1.1 and the preface of an HTTP/2 connection may take, on both listeners.
const headerTimeout = 10 * time.Second

// reloadEvery is how often the server reads its certificate and key again, and a client its CA file. A variable for the tests.
var reloadEvery = 30 * time.Second

// idleTimeout is how long the network listener keeps a connection with no request in flight (HTTP/1.1 between requests, HTTP/2 with no
// open stream): a peer that completes the handshake and goes silent, or stays after a refusal, holds no connection longer. The Rust
// listener closes one after the same time. A variable for the tests.
var idleTimeout = 2 * time.Minute

// TLSConfig is the configuration of one server on the network listener ([ServeTLS]).
type TLSConfig struct {
	// Listen is the TCP address to listen on, host:port (":8443" listens on every address). Required without Listener.
	Listen string
	// Listener, when set, is a listener that the host already has, in place of Listen: a port that a supervisor opened and handed over
	// (the socket activation of systemd), or one that the host wraps, to bound its connections for example. It gives plain connections:
	// TLS is made here. An error of ListenTLS leaves it open, and from then on it is the server's, which closes it.
	//
	// Its connections have to lead to their TCP socket, where the server limits the unsent bytes (Linux, macOS): TCP connections,
	// or wrappers with a NetConn() net.Conn method. Without that, as with netutil.LimitListener, an HTTP/1.1 client that reads
	// slowly may be cut off, and the listener logs that once. So wrap below the listener in another way, or pass the TCP
	// connection through.
	Listener net.Listener
	// CertFile and KeyFile are the PEM files of the server certificate (with its chain) and its key, typically a Secret volume that
	// cert-manager writes. They are read at the start and again every 30 seconds and after a failed handshake; a new pair is taken only
	// when the two match and the certificate is valid now, otherwise the old one is kept and the failure logged.
	CertFile, KeyFile string
	// Authenticator says who the caller of each request is, before its message is decoded: [TokenAuthenticator] (projected
	// ServiceAccount tokens), [SPIFFEAuthenticator] (workload certificates), or a host's own. Required. An authenticator with a method
	// RequestsClientCertificate() bool that answers true makes the handshake ask the client for a certificate (not require one: the
	// authenticator refuses a call without one).
	Authenticator Authenticator
	// Allow decides who may call. Only [AllowCaller] serves here: the kinds that decide by uid ([AllowSameUID], the zero value,
	// [AllowUIDs], [AllowAnyUID], [AllowFunc]) are refused at the start, so that a rule written for uids never meets a workload.
	Allow Allow
	// OnRefused, when set, is told of every call the guard refuses, before the refusal is answered, as Config.OnRefused is. It must not
	// block.
	OnRefused func(Refused)
	// DefaultDeadline, when not 0, is the deadline of a call that carries none, as Config.DefaultDeadline is.
	DefaultDeadline time.Duration
	// ReadMaxBytes is the most bytes the server reads of one request message, on the wire and once it is decompressed, as
	// Config.ReadMaxBytes is: 0 means [DefaultReadMaxBytes] (4 MiB).
	ReadMaxBytes int64
	// MaxConcurrentStreams is how many streams one HTTP/2 connection has open at once: 0 means
	// [DefaultTLSMaxConcurrentStreams] (100); at most 10000.
	MaxConcurrentStreams int
	// MaxReadFrameSize is the largest HTTP/2 frame the server reads: 0 means [DefaultMaxReadFrameSize] (16 KiB, the smallest there
	// is); at most 16 MiB - 1.
	MaxReadFrameSize int
	// AnswerTimeout is how long an answer may make no progress before its stream is ended: 0 means [DefaultAnswerTimeout]
	// (2 minutes). It is not a limit of the whole answer: a long one that is being taken goes on, and so does one whose handler has
	// nothing to say yet. The answer to a refused call has 10 seconds in all.
	AnswerTimeout time.Duration
	// ReceiveWindow is what the server holds of request bodies before the handler reads them, for one connection and for one
	// stream: the flow control window of HTTP/2. 0 means [DefaultReceiveWindow] (1 MiB); from 65535 bytes to 16 MiB. A smaller one
	// holds less memory and makes an upload over a line with a long round trip slower.
	ReceiveWindow int
	// MaxUnaccepted is how many connections may be open that are not accepted: a connection is accepted once a first call on it
	// has passed the Authenticator and Allow, and is then never counted again. A connection counts from the moment it has its
	// place, its handshake included. When all places are taken, further connections wait in a line of at most 8 for each place and
	// no more than a quarter of the soft limit of open files (at least 16), none longer than AcceptTimeout; one not accepted for a
	// while may be closed to make room. 0 means [DefaultMaxUnaccepted] (64), a negative value no limit.
	// An Authenticator that lets an anonymous caller pass makes that caller's connection accepted.
	MaxUnaccepted int
	// AcceptTimeout is how long a connection may stay not accepted, from the moment it has its place: 0 means
	// [DefaultAcceptTimeout] (10 seconds), a negative value no limit. The time its calls are being checked is not counted, up to
	// 30 seconds of it.
	AcceptTimeout time.Duration
	// ShutdownGrace is the time the calls that are running get after the context of ServeTLS ends, as Config.ShutdownGrace is: 0
	// means [DefaultShutdownGrace] (5 seconds), a negative value is refused at the start.
	ShutdownGrace time.Duration
	// Logger is where the listener logs a refusal and a reloaded certificate, as Config.Logger is; nil is slog.Default().
	Logger *slog.Logger
}

// ServeTLS listens on cfg.Listen (or on cfg.Listener) with TLS 1.3 only, serves h at path (HTTP/2 and HTTP/1.1 by ALPN: Connect unary, Connect streaming
// and gRPC, as on the UNIX socket) and returns when ctx ends, after a graceful shutdown bounded by cfg.ShutdownGrace (5 seconds by default). It is the network
// listener of record 0027, beside [Serve], behind the same guard: for every request, after the TLS handshake and before the message is
// decoded, cfg.Authenticator says who the caller is (a refusal is unauthenticated with the reason "token", or unavailable with the
// reason "keys" while it has no keys), then cfg.Allow, the host's rule of [AllowCaller], decides (permission_denied with the rule's
// reason), and cfg.OnRefused is told of each refusal. A refusal is answered in the shape of the protocol the caller spoke, and no byte
// of the message is read. An admitted call reads at most cfg.ReadMaxBytes (4 MiB by default) of a message, compressed or not, and
// reaches h with its [Caller] in the context ([CallerFromContext]; [PeerFromContext] is false here), the correlation id of the request
// and the caller's deadline, or cfg.DefaultDeadline. A connection with no request in flight for 2 minutes is closed.
//
// A connection on which no call was admitted yet is closed cfg.AcceptTimeout (10 seconds) after it got its place, not counting
// the time its calls were being checked, and at most cfg.MaxUnaccepted (64) of them have a place at once: further ones wait for
// one in a line. Its 16th refused call ends it too. Admitted connections have no limit of their number.
//
// One connection has at most cfg.MaxConcurrentStreams streams (100), and the server reads frames of at most cfg.MaxReadFrameSize
// (16 KiB). An answer that makes no progress for cfg.AnswerTimeout (2 minutes) is ended.
//
// It returns an error at once when the configuration is incomplete, when cfg.Allow decides by uid, when cfg.ReadMaxBytes or a limit of
// the connections is out of range, when cfg.ShutdownGrace is negative, or when the certificate cannot be read.
func ServeTLS(ctx context.Context, cfg TLSConfig, path string, h http.Handler) error {
	b, err := ListenTLS(cfg)
	if err != nil {
		return err
	}
	return b.Serve(ctx, path, h)
}

// ListenTLS checks cfg, reads the certificate and binds cfg.Listen (or takes cfg.Listener), and does not serve yet: [Bound.Serve] does, as [ServeTLS] would.
// It returns an error for everything that ServeTLS returns one for at once.
func ListenTLS(cfg TLSConfig) (*Bound, error) {
	switch {
	case cfg.Listen == "" && cfg.Listener == nil:
		return nil, errors.New("socket: ServeTLS needs an address to listen on, or a listener")
	case cfg.Listen != "" && cfg.Listener != nil:
		return nil, errors.New("socket: ServeTLS takes an address or a listener, not both")
	case cfg.CertFile == "" || cfg.KeyFile == "":
		return nil, errors.New("socket: ServeTLS needs a certificate file and a key file")
	case cfg.Authenticator == nil:
		return nil, errors.New("socket: ServeTLS needs an authenticator")
	case cfg.Allow.kind != callerRule:
		return nil, errors.New("socket: ServeTLS takes only AllowCaller: a rule that decides by uid does not serve the network listener")
	}
	limit, err := readMaxBytes(cfg.ReadMaxBytes)
	if err != nil {
		return nil, err
	}
	lim, err := newLimits(cfg.MaxConcurrentStreams, cfg.MaxReadFrameSize, cfg.AnswerTimeout, DefaultTLSMaxConcurrentStreams)
	if err != nil {
		return nil, err
	}
	if w := cfg.ReceiveWindow; w != 0 && (w < minReceiveWindow || w > maxReceiveWindow) {
		return nil, fmt.Errorf("socket: ReceiveWindow %d is not within %d and %d", w, minReceiveWindow, maxReceiveWindow)
	}
	grace, err := shutdownGrace(cfg.ShutdownGrace)
	if err != nil {
		return nil, err
	}
	certs := &certReloader{certFile: cfg.CertFile, keyFile: cfg.KeyFile, log: logger(cfg.Logger), kick: make(chan struct{}, 1)}
	if err := certs.load(); err != nil {
		return nil, fmt.Errorf("socket: the server certificate: %w", err)
	}
	ln := cfg.Listener
	if ln == nil {
		if ln, err = net.Listen("tcp", cfg.Listen); err != nil {
			return nil, err
		}
	}
	return &Bound{
		addr: ln.Addr(),
		serve: func(ctx context.Context, path string, h http.Handler) error {
			return serveTLS(ctx, cfg, ln, certs, limit, lim, grace, path, h)
		},
		close: ln.Close,
	}, nil
}

func serveTLS(ctx context.Context, cfg TLSConfig, ln net.Listener, certs *certReloader, limit int64, lim limits, grace time.Duration, path string, h http.Handler) error {
	tc := &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: certs.get,
		NextProtos:     []string{"h2", "http/1.1"},
	}
	if c, ok := cfg.Authenticator.(interface{ RequestsClientCertificate() bool }); ok && c.RequestsClientCertificate() {
		// The authenticator verifies the certificate, so that a missing or wrong one is refused in the shape of the protocol and
		// told to the observer, as a missing token is: the handshake asks for one and does not require it.
		tc.ClientAuth = tls.RequestClientCert
	}
	mux := http.NewServeMux()
	mux.Handle(path, h)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	g := netGuard{auth: cfg.Authenticator, admit: cfg.Allow.admitCaller, words: cfg.Allow.words, onRefused: cfg.OnRefused, log: logger(cfg.Logger)}
	window := cfg.ReceiveWindow
	if window == 0 {
		window = DefaultReceiveWindow
	}
	srv := &http.Server{
		Handler:           g.middleware(newDenyHandlers(), limitBody(limit, defaultDeadline(cfg.DefaultDeadline, call.Inherit(mux)))),
		Protocols:         &protocols,
		TLSConfig:         tc,
		ReadHeaderTimeout: headerTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          log.New(handshakeWatch{kick: certs.kick}, "", log.LstdFlags),
		HTTP2:             &http.HTTP2Config{MaxReceiveBufferPerConnection: window, MaxReceiveBufferPerStream: window},
		ConnContext:       gatedContext,
	}
	lim.apply(srv)
	limitIdle(srv, idleTimeout)
	rctx, stopReload := context.WithCancel(ctx)
	defer stopReload()
	go certs.run(rctx, reloadEvery)
	errc := make(chan error, 1)
	gated := newGate(ln, cfg.MaxUnaccepted, cfg.AcceptTimeout, logger(cfg.Logger))
	go func() { errc <- srv.ServeTLS(gated, "", "") }()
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
	_ = ln.Close() // the server closes it, but not yet when ctx ended before it began to serve
	return nil
}

// netGuard is the check of the network listener: who is the caller (the authenticator), and is it admitted (the host's rule).
type netGuard struct {
	auth      Authenticator
	admit     func(Caller, string) string
	words     func(Caller) []string // nil when the rule gives no words
	onRefused func(Refused)
	log       *slog.Logger
}

func (g netGuard) middleware(d denyHandlers, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, ok := r.Context().Value(gatedKey{}).(*gated); ok && !n.accepted.Load() {
			defer n.begin()()
			if !n.examine(r.Context()) {
				if r.Context().Err() != nil {
					panic(http.ErrAbortHandler) // its client is gone
				}
				// The connection had its last refused call, or is closed: the authenticator is not asked, nothing is logged or told.
				d.serve(w, r, notExaminedError())
				return
			}
		}
		c := Caller{Kind: CallerWorkload, Remote: r.RemoteAddr}
		reason, err := g.check(r, &c)
		if err != nil {
			code, reason, detail := connect.CodeUnauthenticated, ReasonToken, err.Error()
			if detail == DetailKeys {
				code, reason = connect.CodeUnavailable, ReasonKeys
			}
			g.refuse(Refused{Reason: reason, Procedure: r.URL.Path, Caller: c, Detail: detail})
			noVerdict := detail == DetailKeys || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
			refusedCall(w, r, !noVerdict)
			d.serve(w, r, refusal.New(code, reason, ""))
			return
		}
		if reason != "" {
			g.refuse(Refused{Reason: reason, Known: true, Procedure: r.URL.Path, Caller: c})
			refusedCall(w, r, true)
			d.serve(w, r, refusal.New(connect.CodePermissionDenied, reason, ""))
			return
		}
		ctx := context.WithValue(r.Context(), callerKey{}, c)
		if g.words != nil {
			ctx = context.WithValue(ctx, wordsKey{}, g.words(c))
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// notExaminedError is the answer to a call that is not examined: the message says what to do, and the Refusal detail has the reason
// [ReasonNotExamined].
func notExaminedError() *connect.Error {
	err := connect.NewError(connect.CodeUnavailable, errors.New(notExamined))
	if d, derr := connect.NewErrorDetail(&commonv1alpha1.Refusal{Reason: ReasonNotExamined}); derr == nil {
		err.AddDetail(d)
	}
	return err
}

// check asks the authenticator and then the rule, sets the workload of c, and accepts the connection of a call that passes both.
func (g netGuard) check(r *http.Request, c *Caller) (reason string, err error) {
	n, ok := r.Context().Value(gatedKey{}).(*gated)
	if ok {
		defer n.check()()
	}
	returned := false
	defer func() {
		if ok && !returned && !n.accepted.Load() {
			n.giveBack() // the authenticator panicked: its call keeps no turn
		}
	}()
	wl, err := g.auth.Authenticate(r.Context(), r.Header, r.TLS)
	returned = true
	if err != nil {
		return "", err
	}
	c.Workload = wl
	if reason = g.admit(*c, r.URL.Path); reason == "" {
		acceptCall(r.Context())
	}
	return reason, nil
}

// refuse logs a refusal and tells the observer. The path is what the caller sent, so it is not logged, and neither is a claim that did
// not verify.
func (g netGuard) refuse(f Refused) {
	attrs := []any{"reason", f.Reason, "remote", f.Caller.Remote}
	if f.Detail != "" {
		attrs = append(attrs, "detail", f.Detail)
	}
	if f.Known {
		attrs = append(attrs, "caller", f.Caller.Workload.String())
	}
	g.log.Info("call refused", attrs...)
	if g.onRefused != nil {
		g.onRefused(f)
	}
}

// certReloader holds the server's certificate and reads its files again.
type certReloader struct {
	certFile, keyFile string
	log               *slog.Logger
	kick              chan struct{}

	mu       sync.RWMutex
	cur      *tls.Certificate
	certPEM  []byte
	keyPEM   []byte
	lastKick time.Time
}

// load reads the pair, and takes it when the two match and the certificate is valid now.
func (c *certReloader) load() error {
	certPEM, err := os.ReadFile(c.certFile)
	if err != nil {
		return err
	}
	keyPEM, err := os.ReadFile(c.keyFile)
	if err != nil {
		return err
	}
	c.mu.RLock()
	same := c.cur != nil && bytes.Equal(certPEM, c.certPEM) && bytes.Equal(keyPEM, c.keyPEM)
	c.mu.RUnlock()
	if same {
		return nil
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return err
	}
	now := time.Now()
	if pair.Leaf == nil || now.Before(pair.Leaf.NotBefore) || now.After(pair.Leaf.NotAfter) {
		return errors.New("the certificate is not valid now")
	}
	c.mu.Lock()
	first := c.cur == nil
	c.cur, c.certPEM, c.keyPEM = &pair, certPEM, keyPEM
	c.mu.Unlock()
	if !first {
		c.log.Info("server certificate reloaded", "not_after", pair.Leaf.NotAfter)
	}
	return nil
}

func (c *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cur, nil
}

// run reads the files every interval and after a failed handshake (at most once a second), until ctx ends.
func (c *certReloader) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.kick:
			if time.Since(c.lastKick) < time.Second {
				continue
			}
			c.lastKick = time.Now()
		}
		if err := c.load(); err != nil {
			c.log.Warn("server certificate not reloaded; the old one is kept", "error", err)
		}
	}
}

// handshakeWatch is the error log of the server: a failed handshake asks the reloader to read the certificate again (a client may
// have refused one that was replaced on disk), and every line goes on to the standard logger, as without it.
type handshakeWatch struct{ kick chan struct{} }

func (h handshakeWatch) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("TLS handshake error")) {
		select {
		case h.kick <- struct{}{}:
		default:
		}
	}
	return log.Writer().Write(p)
}
