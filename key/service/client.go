package service

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/common/secretfile"
	"atoom.id/socket"
)

const (
	// maxAnswer is above the largest answer of the service that the driver asks for: 64 values of 4096 octets.
	maxAnswer = 1 << 20
	// maxToken is far above any token; a larger file is the wrong file.
	maxToken = 64 << 10
)

// idleConnTimeout is how long a connection with no call on it is kept: an idle client stops its pings. A test shortens it.
var idleConnTimeout = 30 * time.Second

// backend is one address of the service.
type backend struct {
	http   *http.Client // its connections
	client sealv1alpha1connect.SealServiceClient

	mu    sync.Mutex
	held  time.Time // after "too many": nothing is sent before
	named time.Time // the part of held that the service named itself, with Retry-After
}

func (b *backend) namedUntil() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.named
}

// name notes that the service named the time itself.
func (b *backend) name(until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.named) {
		b.named = until
	}
}

// tokenLook is the token file as it was last read after a refused sign-in.
type tokenLook struct {
	file string

	mu  sync.Mutex
	at  time.Time         // when the last read began
	sum [sha256.Size]byte // the tokenDigest of what that read found
}

// tokenDigest is what two tokens are compared by, the one that was sent and the one of the file: the token without the white space
// around it, which the transports differ in and HTTP drops at the end of a header. Zero when nothing is left.
func tokenDigest(token string) [sha256.Size]byte {
	if token = strings.TrimSpace(token); token == "" {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256([]byte(token))
}

// renewed says whether the file holds another token than the one with the digest sent, which the service refused at
// refused. Refusals that arrived before the last read began take what it found: calls of one moment read the file once.
func (l *tokenLook) renewed(sent [sha256.Size]byte, refused time.Time) bool {
	var none [sha256.Size]byte
	if l.file == "" || sent == none {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.at.After(refused) {
		l.at, l.sum = time.Now(), none
		if raw, err := secretfile.Read(l.file, maxToken); err == nil {
			l.sum = tokenDigest(string(raw))
			clear(raw)
		}
	}
	return l.sum != none && l.sum != sent
}

func (b *backend) heldUntil() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held
}

// now is the time of the waits after "too many".
func (s *Service) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// hold keeps every caller from the address until the time, and says whether the address was not held before, at now.
func (b *backend) hold(until, now time.Time) (first bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	first = !b.held.After(now)
	if until.After(b.held) {
		b.held = until
	}
	return first
}

func (b *backend) close() { b.http.CloseIdleConnections() }

// status is what the driver reads of the HTTP answer of one call and the Connect error does not say: an answer of a proxy or a limiter
// before the service has no Connect error of its own.
type status struct {
	tooMany    bool
	retryAfter time.Duration // the time that the answer names, 0 when it names none
	connected  bool          // the request got a connection
	answered   bool          // something answered that does not speak the protocol, such as a proxy with a page of its own
	named      bool          // the answer has a Retry-After
	again      bool          // the request is sent after the call had sent before
	// sent is the tokenDigest of the token of the request that was answered; zero when it had none.
	sent [sha256.Size]byte
}

type statusKey struct{}

// watch is the context of a try whose status is s.
func (s *status) watch(ctx context.Context) context.Context {
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { s.connected = true }})
	return context.WithValue(ctx, statusKey{}, s)
}

// lost says whether the try got a connection and the connection went before an answer: not a reset of the one stream, and nothing that
// anything answered.
func (s *status) lost(e *callError, err error) bool {
	return e.kind == kindAway && e.cause == "unreachable" && s.connected && !s.answered && !strings.Contains(err.Error(), "stream error:")
}

// recorder counts each request, and notes the status of its answer in the status of the call's context.
type recorder struct {
	next  http.RoundTripper
	calls *tally
}

func (r recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := r.next.RoundTrip(req)
	s, ok := req.Context().Value(statusKey{}).(*status)
	r.calls.add(req.URL.Path, ok && s.again, res)
	if ok && res != nil {
		// An answer of the service that may be lost on its way is Protobuf with status 200; anything else has been said.
		s.answered = s.answered || res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/proto"
		s.named = s.named || res.Header.Get("Retry-After") != ""
		// The transport under this one adds the token to a copy of the request: the answer has the request as it went.
		if res.Request != nil {
			if token, ok := strings.CutPrefix(res.Request.Header.Get("Authorization"), "Bearer "); ok {
				s.sent = tokenDigest(token)
			}
		}
		if res.StatusCode == http.StatusTooManyRequests {
			s.tooMany, s.retryAfter = true, retryAfter(res.Header.Get("Retry-After"), time.Now())
		}
	}
	return res, err
}

func (r recorder) CloseIdleConnections() {
	if c, ok := r.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// retryAfter reads a Retry-After header, seconds or a date; 0 when it says neither.
func retryAfter(value string, now time.Time) time.Duration {
	if n, err := strconv.Atoi(value); err == nil {
		return time.Duration(min(max(n, 0), 1<<20)) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// bearer sends the token of the file, read now, on a connection without TLS: a loopback address or a UNIX socket.
type bearer struct {
	file string
	next http.RoundTripper
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := secretfile.ReadLine(b.file, maxToken)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w: %w", socket.ErrTokenFile, err)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+token)
	return b.next.RoundTrip(req)
}

func (b bearer) CloseIdleConnections() {
	if c, ok := b.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// dial makes one backend for each address. It connects to nothing.
func dial(o Options, calls *tally) ([]*backend, error) {
	if len(o.Addresses) == 0 {
		return nil, errors.New("service: an address is required")
	}
	if (o.CertFile == "") != (o.KeyFile == "") {
		return nil, errors.New("service: a client certificate file and its key file come together")
	}
	var out []*backend
	for i, address := range o.Addresses {
		if slices.Index(o.Addresses, address) != i {
			return nil, errors.New("service: an address is named twice")
		}
		b, err := newBackend(o, address, calls)
		if err != nil {
			return nil, fmt.Errorf("service: address %d: %w", i, err)
		}
		out = append(out, b)
	}
	return out, nil
}

// newBackend makes the client of an address.
func newBackend(o Options, address string, calls *tally) (*backend, error) {
	hc, base, err := dialOne(o, address)
	if err != nil {
		return nil, err
	}
	hc.Transport = recorder{next: hc.Transport, calls: calls}
	// A redirect would carry the token and the key material to an address that was not given.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	opts := append(call.ClientOptions(),
		connect.WithReadMaxBytes(maxAnswer),
		// A compressed answer would leave the keys in pooled buffers of the decompressor too.
		connect.WithAcceptCompression("gzip", nil, nil),
	)
	return &backend{http: hc, client: sealv1alpha1connect.NewSealServiceClient(hc, base, opts...)}, nil
}

var errAddress = errors.New(`not "host:port", "https://host:port", "http://" with a loopback IP address, or "unix:/path"`)

// dialOne makes the client of an address and the base URL of its requests.
func dialOne(o Options, address string) (*http.Client, string, error) {
	if path, ok := strings.CutPrefix(address, "unix:"); ok {
		if !strings.HasPrefix(path, "/") {
			return nil, "", errAddress
		}
		return plain(o, "unix", path), "http://seal", nil
	}
	hostport := address
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
			return nil, "", errAddress
		}
		switch ip := net.ParseIP(u.Hostname()); {
		case u.Scheme == "https":
		case u.Scheme == "http" && ip != nil && ip.IsLoopback() && u.Port() != "":
			return plain(o, "tcp", u.Host), "http://seal", nil
		default:
			return nil, "", errAddress
		}
		hostport = u.Host
	}
	if _, port, err := net.SplitHostPort(hostport); err != nil || port == "" {
		return nil, "", errAddress
	}
	hc, err := socket.DialTLS(socket.DialConfig{
		Address: hostport, ServerName: o.ServerName, CAFile: o.CAFile, TokenFile: o.TokenFile, CertFile: o.CertFile, KeyFile: o.KeyFile,
		// The dial keeps socket.DefaultDialTimeout, whatever the time of a try: a name that takes long to look up is reached too.
		SendPingTimeout: silentAfter, PingTimeout: silentAfter, IdleConnTimeout: idleConnTimeout,
	})
	if err != nil {
		// The error of DialTLS may hold a path.
		return nil, "", errors.New("TLS needs a CA file and a token file or a client certificate, each readable")
	}
	return hc, "https://seal", nil
}

// plain is the client of a loopback address or a UNIX socket: h2c, which a server of package socket speaks, and no proxy.
func plain(o Options, network, address string) *http.Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	var rt http.RoundTripper = &http.Transport{
		Protocols: &protocols,
		// A connection that says nothing is asked, and closed when it does not answer in the time of a try. The wait is that long
		// because a new connection here has no handshake that would wait out a stall: a shorter one ends the second try too.
		HTTP2:           &http.HTTP2Config{SendPingTimeout: silentAfter, PingTimeout: o.TryTimeout},
		IdleConnTimeout: idleConnTimeout,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, address)
		},
	}
	if o.TokenFile != "" {
		rt = bearer{file: o.TokenFile, next: rt}
	}
	return &http.Client{Transport: rt}
}

// isTLS says whether err is a connection that TLS did not make.
func isTLS(err error) bool {
	var certificate *tls.CertificateVerificationError
	var alert tls.AlertError
	var header tls.RecordHeaderError
	var op *net.OpError
	return errors.As(err, &certificate) || errors.As(err, &alert) || errors.As(err, &header) ||
		errors.As(err, &op) && (op.Op == "remote error" || op.Op == "local error")
}
