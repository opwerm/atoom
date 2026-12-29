package interop

// The sealed keys of record 0092 against a real seal block: the block over key/software and store/memory, served over TLS to projected
// tokens, with rules that give each caller its rights for each scope. The library atoom.id/key/sealed is the client. The test is here
// because it needs a block and two drivers, which neither key/sealed nor key/software may require.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/common/call"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/sealed"
	"atoom.id/key/software"
	"atoom.id/socket"
	"atoom.id/socket/satoken"
	"atoom.id/socket/sockettest"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"
)

const sealPurpose = "keys"

var sealPurposes = []seal.Purpose{{Name: sealPurpose, Use: seal.UseSeal, Code: 1}}

var (
	rootDecl    = purpose.Declaration{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}}
	signingDecl = purpose.Declaration{Name: "signing", Algorithm: purpose.ES256, Operations: []purpose.Operation{purpose.Sign}}
	bothDecls   = []purpose.Declaration{rootDecl, signingDecl}
)

// keyService is a key service: the seal block behind the network listener.
type keyService struct {
	ctx     context.Context
	address string
	ca      *sockettest.CA
	cert    string
	certKey string
	issuer  *sockettest.Issuer
	auth    socket.Authenticator
	keys    keyv1alpha1connect.KeyStoreServiceClient // of the block's wrapping key
	items   storev1alpha1connect.ItemServiceClient

	locked atomic.Bool // the block's wrapping key cannot be used
	block  atomic.Pointer[http.Handler]
	calls  atomic.Int32 // the calls that reached the block

	mu     sync.Mutex
	rights map[string]bool // "caller op scope"
}

// lockedKeys is the key driver of the service: while it is locked, no agreement.
type lockedKeys struct {
	keyv1alpha1connect.KeyStoreServiceClient
	locked *atomic.Bool
}

func (k lockedKeys) Ecdh(ctx context.Context, r *connect.Request[keyv1alpha1.EcdhRequest]) (*connect.Response[keyv1alpha1.EcdhResponse], error) {
	if k.locked.Load() {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("locked"))
	}
	return k.KeyStoreServiceClient.Ecdh(ctx, r)
}

// newKeyService makes a service that does not listen yet, at an address that is free.
func newKeyService(t *testing.T) *keyService {
	t.Helper()
	s := &keyService{ca: sockettest.NewCA(t, "key service CA"), issuer: sockettest.NewIssuer(t), rights: map[string]bool{}}
	s.cert, s.certKey = s.ca.ServerFiles(t, "127.0.0.1")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.address = ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.ctx = ctx
	v, err := satoken.New(ctx, satoken.Options{Issuer: s.issuer.URL, Audience: "seal", JWKSCAFile: s.issuer.CAFile})
	if err != nil {
		t.Fatal(err)
	}
	s.auth = socket.TokenAuthenticator(v)

	decl := seal.KeyPurposes("", sealPurposes)
	given := map[string]software.Key{}
	for _, d := range decl {
		k, err := software.NewKey(d.Algorithm)
		if err != nil {
			t.Fatal(err)
		}
		given[d.Name] = k
	}
	driver, err := software.New(software.Options{Purposes: decl, Keys: given, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	khc, kstop := socket.InProcess(driver.Handler())
	t.Cleanup(kstop)
	s.keys = keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...)
	store, err := memory.New(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ihc, istop := socket.InProcess(store.Handler())
	t.Cleanup(istop)
	s.items = storev1alpha1connect.NewItemServiceClient(ihc, "http://store", call.ClientOptions()...)
	s.restartBlock(t)
	return s
}

// restartBlock makes a new block over the same key and store, with no opened data key in memory.
func (s *keyService) restartBlock(t *testing.T) {
	t.Helper()
	b, err := seal.New(context.Background(), seal.Options{
		Keys: lockedKeys{s.keys, &s.locked}, Items: s.items, Purposes: sealPurposes, Installation: "key-service", Wraps: seal.WrapsProven,
		Rules: seal.RulesFunc(func(ctx context.Context, r seal.Request) (seal.Decision, error) {
			c, _ := socket.CallerFromContext(ctx)
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.rights[c.Workload.String()+" "+string(r.Op)+" "+r.Scope] {
				return seal.Decision{}, errors.New("no right")
			}
			return seal.Decision{MayCreate: r.Op == seal.OpSeal}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	_, h := b.Handler()
	h = counted(h, &s.calls)
	s.block.Store(&h)
}

func counted(h http.Handler, n *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h.ServeHTTP(w, r)
	})
}

// listen serves the block, with the largest request that the listener reads; 0 is its default. The returned function stops it.
func (s *keyService) listen(t *testing.T, readMax int64) func() {
	t.Helper()
	bound, err := socket.ListenTLS(socket.TLSConfig{
		Listen: s.address, CertFile: s.cert, KeyFile: s.certKey, Authenticator: s.auth, ReadMaxBytes: readMax,
		Allow:  socket.AllowCaller(func(socket.Caller, string) string { return "" }),
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan error, 1)
	go func() {
		done <- bound.Serve(ctx, "/atoom.seal.v1alpha1.SealService/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			(*s.block.Load()).ServeHTTP(w, r)
		}))
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	t.Cleanup(stop)
	return stop
}

// grant gives or takes a right: what, "open" or "seal", of a caller for the scope of a key.
func (s *keyService) grant(caller, op, key string, has bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rights["sa:ns1/"+caller+" "+op+" site-1."+key] = has
}

// theUsualRights: a server opens both keys, a job opens the root alone, and the keeper of the keys seals them and opens the root.
func theUsualRights(s *keyService) {
	for _, key := range []string{"root", "signing"} {
		s.grant("server", "open", key, true)
		s.grant("keeper", "seal", key, true)
	}
	s.grant("job", "open", "root", true)
	s.grant("keeper", "open", "root", true)
}

// program is the directory of one process: its settings, its token and its sealed files.
type program struct {
	t       *testing.T
	s       *keyService
	dir     string
	name    string
	service map[string]any
	keys    map[string]map[string]any
	maxWait string
}

func newProgram(t *testing.T, s *keyService, name string) *program {
	t.Helper()
	p := &program{t: t, s: s, dir: t.TempDir(), name: name, keys: map[string]map[string]any{}}
	p.service = map[string]any{"address": s.address, "caFile": s.ca.File(), "tokenFile": "token", "audience": "seal", "purpose": sealPurpose}
	for _, key := range []string{"root", "signing"} {
		p.keys[key] = map[string]any{"scope": "site-1." + key}
	}
	p.token("seal", time.Now())
	p.write()
	return p
}

// token writes a projected token of the program's account, for an audience, issued at a time.
func (p *program) token(audience string, at time.Time) string {
	p.t.Helper()
	tok := p.s.issuer.Mint(p.t, sockettest.Token{Claims: p.s.issuer.Claims(audience, "ns1", p.name, at)})
	sockettest.WriteFile(p.t, filepath.Join(p.dir, "token"), []byte(tok))
	return tok
}

func (p *program) path() string { return filepath.Join(p.dir, "settings.json") }

func (p *program) write() {
	p.t.Helper()
	raw, err := json.Marshal(map[string]any{"installation": "site-1", "service": p.service, "keys": p.keys, "maxWait": p.maxWait})
	if err != nil {
		p.t.Fatal(err)
	}
	sockettest.WriteFile(p.t, p.path(), raw)
}

// pin puts a sealed file and what the settings pin of it in place.
func (p *program) pin(key string, v sealedKey) {
	p.t.Helper()
	sockettest.WriteFile(p.t, filepath.Join(p.dir, key+".sealed.json"), v.file)
	p.keys[key]["file"], p.keys[key]["keyId"] = key+".sealed.json", v.keyID
	if v.version != 0 {
		p.keys[key]["rootVersion"] = v.version
	}
	p.write()
}

type sealedKey struct {
	file    []byte
	keyID   string
	version uint32
}

// sealKey seals a key as the keeper does.
func sealKey(t *testing.T, s *keyService, name string, k software.Key, algorithm string) sealedKey {
	t.Helper()
	x, err := sealed.NewSealer(newProgram(t, s, "keeper").path())
	if err != nil {
		t.Fatal(err)
	}
	var file []byte
	// The service may still load the keys of its token issuer: a keeper runs the command again.
	for range 100 {
		if file, err = x.Seal(t.Context(), name, algorithm, k.Octets); err == nil || !strings.Contains(err.Error(), "unavailable") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	return sealedKey{file: file, keyID: k.KeyID, version: k.RootVersion}
}

func newSealedKey(t *testing.T, s *keyService, name, algorithm string) (software.Key, sealedKey) {
	t.Helper()
	k, err := software.NewKey(algorithm)
	if err != nil {
		t.Fatal(err)
	}
	return k, sealKey(t, s, name, k, algorithm)
}

type logged struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (p *program) opener(decls ...purpose.Declaration) (*sealed.Opener, *logged) {
	p.t.Helper()
	log := &logged{}
	o, err := sealed.New(sealed.Options{Settings: p.path(), Purposes: decls, Identify: software.Identify, Logger: slog.New(slog.NewTextHandler(log, nil))})
	if err != nil {
		p.t.Fatal(err)
	}
	return o, log
}

func (p *program) open(decls ...purpose.Declaration) (sealed.Keys, *sealed.Opener, error) {
	p.t.Helper()
	o, _ := p.opener(decls...)
	ctx, cancel := context.WithTimeout(p.t.Context(), 30*time.Second)
	defer cancel()
	keys, err := o.Open(ctx)
	return keys, o, err
}

// after runs change once the opener has waited for the reason, and then returns what Open returned.
func (p *program) after(o *sealed.Opener, code, reason string, change func()) sealed.Keys {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 60*time.Second)
	defer cancel()
	type result struct {
		keys sealed.Keys
		err  error
	}
	done := make(chan result, 1)
	go func() {
		keys, err := o.Open(ctx)
		done <- result{keys, err}
	}()
	for {
		st := o.State()
		if st.Tries > 0 && st.Code == code && st.Reason == reason {
			break
		}
		select {
		case r := <-done:
			p.t.Fatalf("it did not wait for %s %s: %v (state %+v)", code, reason, r.err, st)
		case <-time.After(10 * time.Millisecond):
		}
	}
	change()
	r := <-done
	if r.err != nil {
		p.t.Fatal(r.err)
	}
	return r.keys
}

func TestSealedKeysAgainstARealSealBlock(t *testing.T) {
	s := newKeyService(t)
	// The listener that a part of the test starts serves the parts after it too: it belongs to the whole test.
	whole := t
	stop := s.listen(whole, 0)
	theUsualRights(s)
	root, sealedRoot := newSealedKey(t, s, "root", purpose.ROOT)
	signing, sealedSigning := newSealedKey(t, s, "signing", purpose.ES256)
	programOf := func(t *testing.T, name string) *program {
		t.Helper()
		p := newProgram(t, s, name)
		p.pin("root", sealedRoot)
		p.pin("signing", sealedSigning)
		return p
	}

	t.Run("a server opens its keys, and the driver takes them", func(t *testing.T) {
		keys, _, err := programOf(t, "server").open(bothDecls...)
		if err != nil {
			t.Fatal(err)
		}
		defer keys.Clear()
		if !bytes.Equal(keys["root"].Octets, root.Octets) || !bytes.Equal(keys["signing"].Octets, signing.Octets) {
			t.Fatal("not the keys that were sealed")
		}
		driverOf(t, bothDecls, keys)
	})

	t.Run("one right missing among several refuses all", func(t *testing.T) {
		for _, missing := range []string{"root", "signing"} {
			s.grant("server", "open", missing, false)
			keys, o, err := programOf(t, "server").open(bothDecls...)
			s.grant("server", "open", missing, true)
			if err == nil || keys != nil {
				t.Fatalf("without %s: opened", missing)
			}
			if st := o.State(); st.Code != "permission_denied" || st.Reason != "rule" || st.Tries != 1 {
				t.Errorf("without %s: %+v", missing, st)
			}
			if !strings.Contains(err.Error(), "asked for: root, signing") {
				t.Errorf("%v", err)
			}
		}
	})

	t.Run("a job opens its root alone", func(t *testing.T) {
		job := programOf(t, "job")
		keys, _, err := job.open(rootDecl)
		if err != nil || len(keys) != 1 {
			t.Fatalf("%v %v", keys, err)
		}
		keys.Clear()
		if _, o, err := job.open(bothDecls...); err == nil || o.State().Reason != "rule" {
			t.Errorf("a job opened the keys of the server: %v", err)
		}
		// The right to open is not the right to seal.
		x, err := sealed.NewSealer(job.path())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := x.Seal(t.Context(), "root", purpose.ROOT, root.Octets); err == nil || !strings.Contains(err.Error(), "permission_denied, rule") {
			t.Errorf("a job sealed: %v", err)
		}
		// The right to seal is not the right to open.
		if _, o, err := programOf(t, "keeper").open(signingDecl); err == nil || o.State().Reason != "rule" {
			t.Errorf("the keeper opened the signing key: %v", err)
		}
	})

	t.Run("a value that does not open stops it", func(t *testing.T) {
		p := programOf(t, "server")
		var v map[string]any
		if err := json.Unmarshal(sealedSigning.file, &v); err != nil {
			t.Fatal(err)
		}
		var r map[string]any
		if err := json.Unmarshal(sealedRoot.file, &r); err != nil {
			t.Fatal(err)
		}
		v["envelope"] = r["envelope"] // the value of another address and scope
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		p.pin("signing", sealedKey{file: raw, keyID: signing.KeyID})
		if _, o, err := p.open(bothDecls...); err == nil || o.State().Code != "permission_denied" || o.State().Reason != "open" {
			t.Fatalf("%v %+v", err, o.State())
		}
	})

	t.Run("another file at the same address is noticed by the pinned key_id", func(t *testing.T) {
		_, other := newSealedKey(t, s, "signing", purpose.ES256)
		p := programOf(t, "server")
		p.pin("signing", sealedKey{file: other.file, keyID: signing.KeyID})
		if _, o, err := p.open(bothDecls...); err == nil || o.State().Reason != "key_id" {
			t.Fatalf("%v %+v", err, o.State())
		}
	})

	t.Run("an older root put back is noticed by the pinned version", func(t *testing.T) {
		next, err := software.NextRootVersion(root)
		if err != nil {
			t.Fatal(err)
		}
		p := programOf(t, "server")
		p.pin("root", sealedKey{file: sealedRoot.file, keyID: next.KeyID, version: next.RootVersion})
		if _, o, err := p.open(bothDecls...); err == nil || o.State().Reason != "root_version" {
			t.Fatalf("%v %+v", err, o.State())
		}
	})

	t.Run("a token for another audience is not sent, and a right one later opens", func(t *testing.T) {
		p := programOf(t, "server")
		p.token("something-else", time.Now())
		o, log := p.opener(bothDecls...)
		before := s.calls.Load()
		var tok string
		p.after(o, "unavailable", "token_audience", func() {
			if n := s.calls.Load() - before; n != 0 {
				t.Errorf("%d calls with the wrong token", n)
			}
			tok = p.token("seal", time.Now())
		}).Clear()
		if strings.Contains(log.String(), tok) || strings.Contains(log.String(), p.dir) {
			t.Errorf("the log: %s", log)
		}
	})

	t.Run("a token of a wrong clock is refused, and a right one later opens", func(t *testing.T) {
		p := programOf(t, "server")
		p.token("seal", time.Now().Add(24*time.Hour)) // not valid yet
		o, _ := p.opener(bothDecls...)
		p.after(o, "unauthenticated", "token", func() { p.token("seal", time.Now()) }).Clear()
	})

	t.Run("a locked service is waited for", func(t *testing.T) {
		s.restartBlock(t)
		s.locked.Store(true)
		defer s.locked.Store(false)
		o, _ := programOf(t, "server").opener(bothDecls...)
		programOf(t, "server").after(o, "unavailable", "key", func() { s.locked.Store(false) }).Clear()
	})

	t.Run("a service that is away is waited for", func(t *testing.T) {
		stop()
		p := programOf(t, "server")
		o, log := p.opener(bothDecls...)
		p.after(o, "unavailable", "unreachable", func() { stop = s.listen(whole, 0) }).Clear()
		if st := o.State(); !st.Open || st.Tries < 2 {
			t.Errorf("%+v", st)
		}
		if !strings.Contains(log.String(), "waiting for the key service") || !strings.Contains(log.String(), "the keys are open") {
			t.Errorf("the log: %s", log)
		}
	})

	t.Run("a request at the listener's limit and over it", func(t *testing.T) {
		p := programOf(t, "server")
		request := &sealv1alpha1.OpenRequest{}
		for _, v := range []sealedKey{sealedRoot, sealedSigning} {
			var f struct {
				Purpose, Scope string
				Address        []string
				Envelope       []byte
			}
			if err := json.Unmarshal(v.file, &f); err != nil {
				t.Fatal(err)
			}
			request.Items = append(request.Items, &sealv1alpha1.OpenItem{Purpose: f.Purpose, Scope: f.Scope, Address: f.Address, Envelope: f.Envelope})
		}
		size := proto.Size(request)

		// The program's own limit is exact and stops it before anything is sent.
		p.service["maxRequestBytes"] = size - 1
		p.write()
		if _, err := sealed.New(sealed.Options{Settings: p.path(), Purposes: bothDecls, Identify: software.Identify}); err == nil {
			t.Error("over the program's limit: taken")
		}
		p.service["maxRequestBytes"] = size
		p.write()

		stop()
		stop = s.listen(whole, int64(size))
		keys, _, err := p.open(bothDecls...)
		if err != nil {
			t.Fatalf("at the listener's limit: %v", err)
		}
		keys.Clear()

		// Over the listener's limit the answer means "later", and only a longest wait ends it: why the program has a limit of its own.
		stop()
		stop = s.listen(whole, int64(size)-1)
		p.maxWait = "2s"
		p.write()
		_, o, err := p.open(bothDecls...)
		if !errors.Is(err, sealed.ErrMaxWait) || o.State().Code != "resource_exhausted" {
			t.Errorf("over the listener's limit: %v %+v", err, o.State())
		}
		stop()
		stop = s.listen(whole, 0)
	})

	t.Run("a new root version, in the right order and the wrong one", func(t *testing.T) {
		// The keeper makes version 2 from the root that is in use.
		keeper := programOf(t, "keeper")
		keys, _, err := keeper.open(rootDecl)
		if err != nil {
			t.Fatal(err)
		}
		next, err := software.NextRootVersion(software.Key{Octets: keys["root"].Octets, KeyID: keys["root"].KeyID, RootVersion: keys["root"].RootVersion})
		keys.Clear()
		if err != nil {
			t.Fatal(err)
		}
		sealedNext := sealKey(t, s, "root", next, purpose.ROOT)

		start := func(v sealedKey) keyv1alpha1connect.KeyStoreServiceClient {
			p := programOf(t, "job")
			p.pin("root", v)
			keys, _, err := p.open(rootDecl)
			if err != nil {
				t.Fatal(err)
			}
			defer keys.Clear()
			return driverOf(t, []purpose.Declaration{rootDecl}, keys)
		}
		old, updated := start(sealedRoot), start(sealedNext)
		scope := &keyv1alpha1.EncryptionContext{Domain: "d", Installation: "site-1", Scope: "s", Purpose: "root", Generation: 1}
		encrypt := func(c keyv1alpha1connect.KeyStoreServiceClient) []byte {
			r, err := c.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: scope, Plaintext: []byte("value")}))
			if err != nil {
				t.Fatal(err)
			}
			return r.Msg.GetBlob()
		}
		decrypt := func(c keyv1alpha1connect.KeyStoreServiceClient, blob []byte) error {
			_, err := c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: scope, Blob: blob}))
			return err
		}
		// The processes that decrypt first: they open what the old one and the new one encrypt.
		for _, blob := range [][]byte{encrypt(old), encrypt(updated)} {
			if err := decrypt(updated, blob); err != nil {
				t.Errorf("the right order: %v", err)
			}
		}
		// The one that encrypts first: what it makes does not open where the version is missing.
		err = decrypt(old, encrypt(updated))
		if reason, _ := refusal.Reason(err); reason != "blob" {
			t.Errorf("the wrong order: %v", err)
		}
	})
}

// driverOf makes the software driver over the opened keys, as a host does, and a client of it.
func driverOf(t *testing.T, decls []purpose.Declaration, keys sealed.Keys) keyv1alpha1connect.KeyStoreServiceClient {
	t.Helper()
	opts := software.Options{Purposes: decls, Keys: map[string]software.Key{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for name, k := range keys {
		opts.Keys[name] = software.Key{Octets: k.Octets, KeyID: k.KeyID, RootVersion: k.RootVersion}
	}
	svc, err := software.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(svc.Handler())
	t.Cleanup(stop)
	return keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...)
}

// exists says whether there is a socket at the path.
func exists(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}
