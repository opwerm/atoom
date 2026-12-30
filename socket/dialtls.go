package socket

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"atoom.id/common/age"
	"atoom.id/common/secretfile"
)

// maxTokenBytes is far above any token; a larger file is the wrong file.
const maxTokenBytes = 64 << 10

// DialConfig is the configuration of a client of the network listener ([DialTLS]).
type DialConfig struct {
	// Address is the TCP address dialled, host:port: what the network reaches, such as a Service name inside the cluster
	// ("seal.example.svc:8443").
	Address string
	// ServerName is the name the server's certificate must carry, when it is not the host of Address: a certificate is verified against
	// this name and no other, so a certificate valid only for the dialled host is refused when ServerName is set. Empty means the
	// host of Address (an IP address is then checked against the certificate's IP addresses).
	ServerName string
	// CAFile is the PEM file of the certificates that sign the server's certificate. It is read at the start and again every 30
	// seconds, so that a rotation of the CA needs no restart; a read that fails keeps the old set and is logged. There is no switch
	// that skips the verification.
	CAFile string
	// TokenFile is the file of the token sent as "Authorization: Bearer" (a projected ServiceAccount token, which the kubelet replaces
	// atomically). It is read at each call; a file that is missing or empty fails the call on the client, before anything is sent.
	// Required unless CertFile and KeyFile are set.
	TokenFile string
	// CheckToken, when set, is asked about the token of TokenFile before each request that would carry it. An error fails the call on
	// the client, nothing is sent, and errors.Is sees it. A caller uses it to hold the token to what it may show this server, such as its
	// audience, so that a wrong mount never gives the server a token of something else. The error must not hold the token.
	CheckToken func(token string) error
	// CertFile and KeyFile, when set, are the PEM files of the client's workload certificate and key (a SPIFFE certificate that
	// csi-driver-spiffe writes), presented when the server asks for one. They are read at the start and again every 30 seconds, at the
	// next dial; a new pair is taken only when the two match, otherwise the old one is kept and the failure logged.
	CertFile, KeyFile string
	// DialTimeout is the longest that one connection may take to be made, the TCP connect and the TLS handshake together; 0 or less
	// is [DefaultDialTimeout]. It bounds the dial alone, never a request: a dial goes on when the request that began it has ended.
	DialTimeout time.Duration
	// SendPingTimeout, when above 0, asks an HTTP/2 connection with a ping when nothing was received on it for this long, and the
	// connection is closed, with the calls on it, when no answer comes within PingTimeout (0 is Go's default, 15 seconds). So a
	// connection that died without a word is left. Off when 0; an HTTP/1.1 connection is never asked.
	SendPingTimeout, PingTimeout time.Duration
	// IdleConnTimeout, when above 0, closes a connection that has had no request on it for this long, and with it the pings. Off
	// when 0: the connection is kept until it breaks or the client's CloseIdleConnections is called.
	IdleConnTimeout time.Duration
}

// DefaultDialTimeout is the DialTimeout of a [DialConfig] that sets none.
const DefaultDialTimeout = 10 * time.Second

// ErrTokenFile is what errors.Is finds in the error of a call that a client of [DialTLS] did not send because its token file is
// missing, unreadable or empty.
var ErrTokenFile = errors.New("socket: the token file")

// DialTLS returns an http.Client of a server on the network listener ([ServeTLS]): TLS 1.3 only, the server's certificate verified
// against cfg.CAFile and the server name, HTTP/2 (or HTTP/1.1 when the server offers only that), the token of cfg.TokenFile on every
// request, and the client certificate of cfg.CertFile when the server asks for one. Every request goes to cfg.Address whatever the host of its URL, and only an https URL is sent, so that a token never
// travels in clear: a generated client takes it with a base URL such as "https://seal".
func DialTLS(cfg DialConfig) (*http.Client, error) {
	host, _, err := net.SplitHostPort(cfg.Address)
	switch {
	case err != nil:
		return nil, fmt.Errorf("socket: DialTLS: the address %q is not host:port", cfg.Address)
	case cfg.CAFile == "":
		return nil, errors.New("socket: DialTLS needs a CA file")
	case (cfg.CertFile == "") != (cfg.KeyFile == ""):
		return nil, errors.New("socket: DialTLS takes a client certificate file and its key file together")
	case cfg.TokenFile == "" && cfg.CertFile == "":
		return nil, errors.New("socket: DialTLS needs a token file or a client certificate")
	}
	name := cfg.ServerName
	if name == "" {
		name = host
	}
	roots := &caReloader{file: cfg.CAFile, every: reloadEvery, now: time.Now}
	if err := roots.load(); err != nil {
		return nil, fmt.Errorf("socket: DialTLS: the CA file: %w", err)
	}
	var pair *pairReloader
	if cfg.CertFile != "" {
		pair = &pairReloader{certFile: cfg.CertFile, keyFile: cfg.KeyFile, every: reloadEvery, now: time.Now}
		if err := pair.load(); err != nil {
			return nil, fmt.Errorf("socket: DialTLS: the client certificate: %w", err)
		}
	}
	limit := cfg.DialTimeout
	if limit <= 0 {
		limit = DefaultDialTimeout
	}
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		// http.Transport does not end a dial with the request that began it, and its handshake limit is for its own TLS alone.
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		var d net.Dialer
		raw, err := d.DialContext(ctx, "tcp", cfg.Address)
		if err != nil {
			return nil, err
		}
		tc := &tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    roots.pool(),
			ServerName: name,
			NextProtos: []string{"h2", "http/1.1"},
		}
		if pair != nil {
			cert := pair.get()
			tc.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
		}
		c := tls.Client(raw, tc)
		if err := c.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return c, nil
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	tr := &http.Transport{
		DialTLSContext:    dial,
		Protocols:         &protocols,
		ForceAttemptHTTP2: true,
		IdleConnTimeout:   max(cfg.IdleConnTimeout, 0),
	}
	if cfg.SendPingTimeout > 0 {
		tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: cfg.SendPingTimeout, PingTimeout: cfg.PingTimeout}
	}
	if cfg.TokenFile == "" {
		return &http.Client{Transport: httpsOnly{next: tr}}, nil
	}
	return &http.Client{Transport: tokenTransport{file: cfg.TokenFile, check: cfg.CheckToken, next: tr}}, nil
}

// CloseIdleConnections closes the idle connections, so that the next call dials again (and presents the client certificate as it is
// on disk then).
func (t tokenTransport) CloseIdleConnections() { closeIdle(t.next) }

// CloseIdleConnections closes the idle connections.
func (t httpsOnly) CloseIdleConnections() { closeIdle(t.next) }

func closeIdle(rt http.RoundTripper) {
	if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// httpsOnly sends https URLs only, so that a client of DialTLS never sends a request in clear.
type httpsOnly struct{ next http.RoundTripper }

func (t httpsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("socket: a client of DialTLS sends https URLs only, not %q", r.URL.Scheme)
	}
	return t.next.RoundTrip(r)
}

// tokenTransport reads the token file at each request and sends it as a bearer token, over https only.
type tokenTransport struct {
	file  string
	check func(string) error
	next  http.RoundTripper
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	fail := func(err error) (*http.Response, error) {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	if r.URL.Scheme != "https" {
		return fail(fmt.Errorf("socket: a client of DialTLS sends https URLs only, not %q", r.URL.Scheme))
	}
	raw, err := secretfile.Read(t.file, maxTokenBytes)
	if err != nil && !errors.Is(err, secretfile.ErrEmpty) {
		return fail(fmt.Errorf("%w: %w", ErrTokenFile, err))
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return fail(fmt.Errorf("%w is empty", ErrTokenFile))
	}
	if t.check != nil {
		if err := t.check(token); err != nil {
			return fail(fmt.Errorf("socket: the token is not sent: %w", err))
		}
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return t.next.RoundTrip(r)
}

// caReloader holds the client's CA certificates and reads their file again every reloadEvery, at the next dial.
type caReloader struct {
	file  string
	every time.Duration // its age is that of package age: a frozen process is counted
	now   func() time.Time

	mu   sync.Mutex
	cur  *x509.CertPool
	read time.Time
}

func (c *caReloader) load() error {
	raw, err := os.ReadFile(c.file)
	if err != nil {
		return err
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(raw) {
		return errors.New("no certificate in the file")
	}
	c.mu.Lock()
	c.cur, c.read = p, c.now()
	c.mu.Unlock()
	return nil
}

func (c *caReloader) pool() *x509.CertPool {
	c.mu.Lock()
	stale := age.Of(c.now(), c.read) >= c.every
	if stale {
		c.read = c.now() // one reader per interval
	}
	c.mu.Unlock()
	if stale {
		if err := c.load(); err != nil {
			slog.Warn("CA file not reloaded; the old certificates are kept", "error", err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

// pairReloader holds the client's certificate and reads its files again every reloadEvery, at the next dial.
type pairReloader struct {
	certFile, keyFile string
	every             time.Duration
	now               func() time.Time

	mu   sync.Mutex
	cur  *tls.Certificate
	read time.Time
}

func (p *pairReloader) load() error {
	pair, err := tls.LoadX509KeyPair(p.certFile, p.keyFile)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.cur, p.read = &pair, p.now()
	p.mu.Unlock()
	return nil
}

func (p *pairReloader) get() *tls.Certificate {
	p.mu.Lock()
	stale := age.Of(p.now(), p.read) >= p.every
	if stale {
		p.read = p.now()
	}
	p.mu.Unlock()
	if stale {
		if err := p.load(); err != nil {
			slog.Warn("client certificate not reloaded; the old one is kept", "error", err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}
