package openai

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"
)

const early = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"

// eager listens and writes a whole answer to every connection before it reads anything of it.
func eager(t *testing.T, config *tls.Config) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if config != nil {
		l = tls.NewListener(l, config)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.WriteString(c, early)
				_, _ = io.Copy(io.Discard, c) // until the client closes, so that nothing is reset
			})
		}
	})
	t.Cleanup(func() { _ = l.Close(); wg.Wait() })
	return l.Addr().String()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func post(ctx context.Context, c *http.Client, url string) (string, *tls.ConnectionState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		return "", nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return string(b), res.TLS, err
}

// What a server writes before the request never reaches the standard logger. The test sets that logger: it runs alone.
func TestAServerThatWritesFirstPrintsNothing(t *testing.T) {
	var printed syncBuffer
	before := log.Writer()
	log.SetOutput(&printed)
	defer log.SetOutput(before)

	// The certificate of net/http/httptest, which names 127.0.0.1 and example.com.
	s := httptest.NewTLSServer(http.NotFoundHandler())
	config := &tls.Config{Certificates: s.TLS.Certificates, MinVersion: tls.VersionTLS12}
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	s.Close()

	// GotConn runs when the transport has started to read the connection and before it counts the request: the pause there lets
	// the server's bytes be read at that point, every time.
	pause := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { time.Sleep(20 * time.Millisecond) }}
	for name, c := range map[string]struct {
		url string
		e   endpoint
	}{
		"http":  {"http://" + eager(t, nil), endpoint{loopback: true}},
		"https": {"https://" + eager(t, config), endpoint{loopback: true, roots: roots}},
	} {
		hc := client(c.e)
		for range 3 {
			ctx, cancel := context.WithTimeout(httptrace.WithClientTrace(t.Context(), pause), 5*time.Second)
			body, _, err := post(ctx, hc, c.url)
			cancel()
			if err != nil || body != "ok" {
				t.Fatalf("%s: %q, %v", name, body, err)
			}
		}
	}
	if out := printed.String(); out != "" {
		t.Errorf("the standard logger got: %.200q", out)
	}
}

// The certificate is checked for the host of the address, the address is checked at dial time, and HTTP/1.1 is spoken.
func TestTheHeldTLSConnectionKeepsItsChecks(t *testing.T) {
	var proto string
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto = r.Proto
		_, _ = io.WriteString(w, "ok")
	}))
	s.EnableHTTP2 = true
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	defer s.Close()
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	_, port, err := net.SplitHostPort(s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if body, _, err := post(ctx, client(endpoint{loopback: true, roots: roots}), s.URL); err != nil || body != "ok" || proto != "HTTP/1.1" {
		t.Errorf("a known certificate: %q, %q, %v", body, proto, err)
	}
	if _, _, err := post(ctx, client(endpoint{loopback: true}), s.URL); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("an unknown certificate: %v", err)
	}
	// The certificate does not name localhost.
	if _, _, err := post(ctx, client(endpoint{loopback: true, roots: roots}), "https://localhost:"+port); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("another name: %v", err)
	}
	if _, _, err := post(ctx, client(endpoint{loopback: true, roots: roots}), "https://0.0.0.0:"+port); err == nil || !strings.Contains(err.Error(), "does not resolve to loopback") {
		t.Errorf("another address: %v", err)
	}
}
