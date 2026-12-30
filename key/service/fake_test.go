package service_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// fake stands in for a service of the seal contract: AES-256-GCM under one key for each purpose and scope, with the purpose, the scope
// and the address as associated data, and the refusals of the contract. It is not the block; tools/interop runs the driver against that.
type fake struct {
	sealv1alpha1connect.UnimplementedSealServiceHandler

	mu     sync.Mutex
	keys   map[string]cipher.AEAD
	tokens []string // the bearer of each request

	// rights refuses a call with the error it returns; nil allows.
	rights func(op, purpose, scope string) error
	// fault answers in place of the service when it returns true.
	fault func(w http.ResponseWriter, r *http.Request) bool
	// hold is waited for by each Open.
	hold chan struct{}

	calls, opens, seals atomic.Int32
	out, most           atomic.Int32 // the calls inside the service now, and the most at once
	batches             []int        // the items of each Open
}

func newFake() *fake { return &fake{keys: map[string]cipher.AEAD{}} }

func (f *fake) aead(name string) cipher.AEAD {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.keys[name]; a != nil {
		return a
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	b, _ := aes.NewCipher(key)
	a, _ := cipher.NewGCMWithRandomNonce(b)
	f.keys[name] = a
	return a
}

func aad(address []string) []byte {
	var out []byte
	for _, p := range address {
		out = binary.BigEndian.AppendUint32(out, uint32(len(p))) //nolint:gosec // a test's short string
		out = append(out, p...)
	}
	return out
}

var servicePurposes = []string{"pairs", "data"}

func (f *fake) allow(op, p, scope string) error {
	if !slices.Contains(servicePurposes, p) {
		return refusal.New(connect.CodeInvalidArgument, "purpose", "purpose")
	}
	f.mu.Lock()
	rights := f.rights
	f.mu.Unlock()
	if rights == nil {
		return nil
	}
	err := rights(op, p, scope)
	if errors.Is(err, errReset) {
		panic(http.ErrAbortHandler)
	}
	return err
}

// errReset, from rights, makes the server give up the request: the client sees a reset stream.
var errReset = errors.New("reset")

func (f *fake) setRights(r func(op, purpose, scope string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rights = r
}

func (f *fake) Capabilities(context.Context, *connect.Request[sealv1alpha1.CapabilitiesRequest]) (*connect.Response[sealv1alpha1.CapabilitiesResponse], error) {
	out := &sealv1alpha1.CapabilitiesResponse{}
	for _, p := range servicePurposes {
		out.Purposes = append(out.Purposes, &sealv1alpha1.PurposeInfo{Name: p, Use: sealv1alpha1.Use_USE_SEAL})
	}
	return connect.NewResponse(out), nil
}

func (f *fake) Seal(_ context.Context, r *connect.Request[sealv1alpha1.SealRequest]) (*connect.Response[sealv1alpha1.SealResponse], error) {
	f.seals.Add(1)
	m := r.Msg
	if err := f.allow("seal", m.Purpose, m.Scope); err != nil {
		return nil, err
	}
	env := f.aead(m.Purpose+"/"+m.Scope).Seal([]byte("fake00"), nil, m.Plaintext, aad(m.Address)) //nolint:gosec // the nil nonce of NewGCMWithRandomNonce
	return connect.NewResponse(&sealv1alpha1.SealResponse{Envelope: env}), nil
}

func (f *fake) Open(ctx context.Context, r *connect.Request[sealv1alpha1.OpenRequest]) (*connect.Response[sealv1alpha1.OpenResponse], error) {
	f.opens.Add(1)
	f.mu.Lock()
	f.batches = append(f.batches, len(r.Msg.Items))
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := &sealv1alpha1.OpenResponse{}
	for _, it := range r.Msg.Items {
		if err := f.allow("open", it.Purpose, it.Scope); err != nil {
			return nil, err
		}
		rest, ok := strings.CutPrefix(string(it.Envelope), "fake00")
		var pt []byte
		var err error
		if ok {
			pt, err = f.aead(it.Purpose+"/"+it.Scope).Open(nil, nil, []byte(rest), aad(it.Address))
		}
		if !ok || err != nil {
			return nil, refusal.New(connect.CodePermissionDenied, "open", "")
		}
		out.Plaintexts = append(out.Plaintexts, pt)
	}
	return connect.NewResponse(out), nil
}

func (f *fake) handler() http.Handler {
	_, h := sealv1alpha1connect.NewSealServiceHandler(f)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		n := f.out.Add(1)
		defer f.out.Add(-1)
		for {
			most := f.most.Load()
			if n <= most || f.most.CompareAndSwap(most, n) {
				break
			}
		}
		f.mu.Lock()
		f.tokens = append(f.tokens, r.Header.Get("Authorization"))
		fault := f.fault
		f.mu.Unlock()
		if fault != nil && fault(w, r) {
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (f *fake) setFault(fault func(w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fault = fault
}

// answer makes a fault that refuses every call with a Connect error.
func answer(code connect.Code, reason string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		_ = connect.NewErrorWriter().Write(w, r, refusal.New(code, reason, ""))
		return true
	}
}

// pki is the certificates of a test.
type pki struct {
	ca    *sockettest.CA
	token string // a file
}

func newPKI(t *testing.T) pki {
	t.Helper()
	p := pki{ca: sockettest.NewCA(t, "key service CA"), token: filepath.Join(t.TempDir(), "token")}
	sockettest.WriteFile(t, p.token, []byte("first\n"))
	return p
}

// server is the fake behind TLS, with a certificate that may be changed.
type server struct {
	*fake
	addr string
	cert atomic.Pointer[tls.Certificate]
	// client is the certificate of the client of the last handshake that had one.
	client atomic.Pointer[x509.Certificate]
	srv    *httptest.Server
}

func certificate(t *testing.T, ca *sockettest.CA) *tls.Certificate {
	t.Helper()
	certFile, keyFile := ca.ServerFiles(t, "127.0.0.1")
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	return &c
}

func serve(t *testing.T, p pki, f *fake) *server {
	t.Helper()
	s := &server{fake: f}
	s.cert.Store(certificate(t, p.ca))
	s.srv = httptest.NewUnstartedServer(f.handler())
	s.srv.EnableHTTP2 = true
	s.srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	s.srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		// The certificate of each handshake is the one that is set now; a client of an IP address sends no server name, so
		// GetCertificate would not be asked.
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}, Certificates: []tls.Certificate{*s.cert.Load()},
				ClientAuth: tls.RequestClientCert,
				VerifyConnection: func(cs tls.ConnectionState) error {
					if len(cs.PeerCertificates) > 0 {
						s.client.Store(cs.PeerCertificates[0])
					}
					return nil
				},
			}, nil
		},
	}
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)
	s.addr = strings.TrimPrefix(s.srv.URL, "https://")
	return s
}

// down is an address at which nothing listens.
const down = "127.0.0.1:1"

func rootDecl(name string, ops ...purpose.Operation) purpose.Declaration {
	return purpose.Declaration{Name: name, Algorithm: purpose.ROOT, Operations: ops}
}

var both = []purpose.Declaration{rootDecl("root", purpose.Encrypt, purpose.Decrypt)}

func options(p pki, decls []purpose.Declaration, addresses ...string) service.Options {
	return service.Options{
		Addresses: addresses, CAFile: p.ca.File(), TokenFile: p.token, SealPurpose: "pairs", Purposes: decls,
		Logger: slog.New(slog.DiscardHandler),
	}
}

// start is the service of the options, and a client of it in process.
func start(t *testing.T, o service.Options) (*service.Service, keyv1alpha1connect.KeyStoreServiceClient) {
	t.Helper()
	svc, err := service.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	hc, stop := socket.InProcess(svc.Handler())
	t.Cleanup(stop)
	return svc, keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...)
}

func ec(generation uint64) *keyv1alpha1.EncryptionContext {
	return &keyv1alpha1.EncryptionContext{Domain: "d", Installation: "i", Scope: "s", Purpose: "p", Generation: generation}
}

func encrypt(ctx context.Context, c keyv1alpha1connect.KeyStoreServiceClient, generation uint64, plaintext string) ([]byte, error) {
	res, err := c.Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec(generation), Plaintext: []byte(plaintext)}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Blob, nil
}

func decrypt(ctx context.Context, c keyv1alpha1connect.KeyStoreServiceClient, generation uint64, blob []byte) (string, error) {
	res, err := c.Decrypt(ctx, connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: ec(generation), Blob: blob}))
	if err != nil {
		return "", err
	}
	return string(res.Msg.Plaintext), nil
}

// is says whether err is the refusal of a code and a reason.
func is(err error, code connect.Code, reason string) bool {
	r, _ := refusal.Reason(err)
	var ce *connect.Error
	return errors.As(err, &ce) && ce.Code() == code && r == reason
}

func wantRefusal(t *testing.T, what string, err error, code connect.Code, reason string) {
	t.Helper()
	if !is(err, code, reason) {
		r, _ := refusal.Reason(err)
		t.Errorf("%s: %v (reason %q), want %s %q", what, err, r, code, reason)
	}
}
