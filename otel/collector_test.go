package otel

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// clean unsets every variable of OpenTelemetry for the test: the libraries read the environment themselves.
func clean(t *testing.T, set map[string]string) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "OTEL_") {
			t.Setenv(name, "") // restores the value after the test
			_ = os.Unsetenv(name)
		}
	}
	for k, v := range set {
		t.Setenv(k, v)
	}
}

type request struct {
	path   string
	header http.Header
	body   []byte // decompressed
}

// recorder is a collector that keeps what it gets.
type recorder struct {
	mu   sync.Mutex
	reqs []request
}

func (c *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body = z
	}
	b, _ := io.ReadAll(body)
	c.mu.Lock()
	c.reqs = append(c.reqs, request{path: r.URL.Path, header: r.Header.Clone(), body: b})
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func (c *recorder) requests() []request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.reqs)
}

func (c *recorder) paths() []string {
	var out []string
	for _, r := range c.requests() {
		if !slices.Contains(out, r.path) {
			out = append(out, r.path)
		}
	}
	slices.Sort(out)
	return out
}

func (c *recorder) all() []byte {
	var out []byte
	for _, r := range c.requests() {
		out = append(out, r.body...)
	}
	return out
}

func collect(t *testing.T) (*recorder, *httptest.Server) {
	t.Helper()
	c := &recorder{}
	s := httptest.NewServer(c)
	t.Cleanup(s.Close)
	return c, s
}

// lines is a stderr for a test.
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *lines) handler() slog.Handler { return slog.NewJSONHandler(l, nil) }

// countDials counts the connections that the clients of this package open.
func countDials(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := dialControl
	dialControl = func(string) { n.Add(1) }
	t.Cleanup(func() { dialControl = old })
	return &n
}

// listenDefault listens where the libraries send when no address is set, and counts who comes. A port that is taken on this machine
// is left out, and the test says so.
func listenDefault(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	for _, address := range []string{"127.0.0.1:4318", "[::1]:4318"} {
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Logf("not listening on %s: %v", address, err)
			continue
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				n.Add(1)
				_ = conn.Close()
			}
		}()
	}
	return &n
}
