package sealed

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/key/purpose"
	"atoom.id/socket/sockettest"
)

// The tests here use a stand-in of the service, which says what each call gets. The library against a real seal block, with its rules,
// is tested in tools/interop.

// secretMark is in every value of the stand-in, and serverMark in every message of its errors: neither may reach a log or an error.
const (
	secretMark = "SECRET-OCTETS" //nolint:gosec // a mark to look for, not a credential
	serverMark = "SERVER-MESSAGE"
)

type stand struct {
	sealv1alpha1connect.UnimplementedSealServiceHandler
	address string
	ca      *sockettest.CA

	mu      sync.Mutex
	values  map[string][]byte // by envelope
	answers []error           // the errors of the next calls, in order; then the values
	hang    bool              // a call is not answered until its client gives up
	alter   func([][]byte) [][]byte
	opens   int
	seals   int
	last    *sealv1alpha1.OpenRequest
	auth    []string
}

func (s *stand) Open(ctx context.Context, r *connect.Request[sealv1alpha1.OpenRequest]) (*connect.Response[sealv1alpha1.OpenResponse], error) {
	s.mu.Lock()
	s.opens++
	s.last = r.Msg
	s.auth = append(s.auth, r.Header().Get("Authorization"))
	hang := s.hang
	var answer error
	if len(s.answers) > 0 {
		answer, s.answers = s.answers[0], s.answers[1:]
	}
	var values [][]byte
	for _, it := range r.Msg.GetItems() {
		values = append(values, bytes.Clone(s.values[string(it.GetEnvelope())]))
	}
	if s.alter != nil {
		values = s.alter(values)
	}
	s.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if answer != nil {
		return nil, answer
	}
	return connect.NewResponse(&sealv1alpha1.OpenResponse{Plaintexts: values}), nil
}

func (s *stand) Seal(_ context.Context, r *connect.Request[sealv1alpha1.SealRequest]) (*connect.Response[sealv1alpha1.SealResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seals++
	if len(s.answers) > 0 {
		answer := s.answers[0]
		s.answers = s.answers[1:]
		return nil, answer
	}
	envelope := []byte("envelope " + strconv.Itoa(s.seals) + " of " + r.Msg.GetScope())
	s.values[string(envelope)] = bytes.Clone(r.Msg.GetPlaintext())
	return connect.NewResponse(&sealv1alpha1.SealResponse{Envelope: envelope}), nil
}

func (s *stand) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens
}

func (s *stand) next(answers ...error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = answers
}

// says is a refusal of the service with a reason and a message that must not be repeated.
func says(code connect.Code, reason string) error {
	err := refusal.New(code, reason, "")
	withMessage := connect.NewError(code, errors.New(serverMark))
	for _, d := range err.Details() {
		withMessage.AddDetail(d)
	}
	return withMessage
}

func startStand(t *testing.T) *stand {
	t.Helper()
	s := &stand{ca: sockettest.NewCA(t, "sealed test CA"), values: map[string][]byte{}}
	path, h := sealv1alpha1connect.NewSealServiceHandler(s, codec.HandlerOptions()...)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	s.address = serveTLS(t, s.ca, mux)
	return s
}

func serveTLS(t *testing.T, ca *sockettest.CA, h http.Handler) string {
	t.Helper()
	pair := ca.Issue(t, sockettest.Leaf{Names: []string{"127.0.0.1"}})
	cert, err := tls.X509KeyPair(pair.CertPEM, pair.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// value is a key as the stand-in keeps it, and identify reads it back.
func value(algorithm, id string, version uint32) []byte {
	return fmt.Appendf(nil, "%s %s %d %s", algorithm, id, version, secretMark)
}

func identify(algorithm string, octets []byte) (string, uint32, error) {
	f := strings.Fields(string(octets))
	if len(f) != 4 || f[0] != algorithm {
		return "", 0, errors.New("not such a key: " + string(octets))
	}
	v, err := strconv.ParseUint(f[2], 10, 32)
	return f[1], uint32(v), err
}

var declared = []purpose.Declaration{
	{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}},
	{Name: "signing", Algorithm: purpose.ES256, Operations: []purpose.Operation{purpose.Sign}},
}

// files is a program's directory: its settings, its sealed files, its CA file and its token.
type files struct {
	dir      string
	settings map[string]any
	sealed   map[string]map[string]any
}

// program writes the directory of a program with the two declared keys, sealed by the stand-in.
func program(t *testing.T, s *stand) *files {
	t.Helper()
	f := &files{dir: t.TempDir(), sealed: map[string]map[string]any{}}
	keys := map[string]any{}
	for _, d := range declared {
		scope := "site-1." + d.Name
		envelope := []byte("sealed " + d.Name)
		var version uint32
		if d.Algorithm == purpose.ROOT {
			version = 2
		}
		s.mu.Lock()
		s.values[string(envelope)] = value(d.Algorithm, "id-"+d.Name, version)
		s.mu.Unlock()
		entry := map[string]any{"file": d.Name + ".sealed.json", "scope": scope, "keyId": "id-" + d.Name}
		if version != 0 {
			entry["rootVersion"] = version
		}
		keys[d.Name] = entry
		f.sealed[d.Name] = map[string]any{
			"version": 1, "algorithm": d.Algorithm, "purpose": "keys", "scope": scope,
			"address": []string{addressForm, "site-1", d.Name, d.Algorithm}, "envelope": base64.StdEncoding.EncodeToString(envelope),
		}
	}
	f.settings = map[string]any{
		"installation": "site-1",
		"service":      map[string]any{"address": s.address, "caFile": s.ca.File(), "tokenFile": "token", "purpose": "keys"},
		"keys":         keys,
	}
	f.token(t, "a-token")
	f.write(t)
	return f
}

func (f *files) service() map[string]any { return f.settings["service"].(map[string]any) }
func (f *files) key(n string) map[string]any {
	return f.settings["keys"].(map[string]any)[n].(map[string]any)
}
func (f *files) path() string { return filepath.Join(f.dir, "settings.json") }
func (f *files) token(t *testing.T, tok string) {
	t.Helper()
	sockettest.WriteFile(t, filepath.Join(f.dir, "token"), []byte(tok+"\n"))
}

func (f *files) write(t *testing.T) {
	t.Helper()
	write := func(name string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("settings.json", f.settings)
	for name, v := range f.sealed {
		write(name+".sealed.json", v)
	}
}

// fakeClock passes the time of each sleep at once.
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	sleeps []time.Duration
	after  func(sleeps int) // called in each sleep
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.sleeps = append(c.sleeps, d)
	n, after := len(c.sleeps), c.after
	c.mu.Unlock()
	if after != nil {
		after(n)
	}
	return ctx.Err()
}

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

func newClock() *fakeClock { return &fakeClock{t: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)} }

// opener makes an Opener of the program over the fake clock, with its log in the returned buffer.
func opener(t *testing.T, f *files, clock *fakeClock, change ...func(*Options)) (*Opener, *lines) {
	t.Helper()
	out := &lines{}
	o := Options{Settings: f.path(), Purposes: declared, Identify: identify, Logger: slog.New(slog.NewTextHandler(out, nil)), clock: clock}
	for _, c := range change {
		c(&o)
	}
	p, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return p, out
}
