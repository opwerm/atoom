package service_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/driver"
	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

func TestTheKitOfTheKeyPort(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	_, c := start(t, options(p, conformance.RootDeclaration(), s.addr))
	var out bytes.Buffer
	if err := conformance.Run(t.Context(), c, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if !strings.Contains(out.String(), "ok   a root encrypts and decrypts under a context") {
		t.Fatalf("the root cases did not run:\n%s", &out)
	}
}

// The address is a stored form: every blob is bound to it.
func TestTheAddressOfAContext(t *testing.T) {
	got := service.Address(&keyv1alpha1.EncryptionContext{Domain: "a", Installation: "b", Scope: "c", Purpose: "d", Generation: 18446744073709551615})
	want := []string{"atoom.key.root.v1", "a", "b", "c", "d", "18446744073709551615"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	// What moves from one field to the next changes the parts.
	one := service.Address(&keyv1alpha1.EncryptionContext{Domain: "ab", Installation: "c", Scope: "s", Purpose: "p"})
	two := service.Address(&keyv1alpha1.EncryptionContext{Domain: "a", Installation: "bc", Scope: "s", Purpose: "p"})
	if slices.Equal(one, two) {
		t.Fatal("two contexts have one address")
	}
}

// Each field of the context is bound: a blob opens under its own context and no other.
func TestEveryFieldOfTheContextIsBound(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	_, c := start(t, options(p, both, s.addr))
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*keyv1alpha1.EncryptionContext){
		"domain":       func(c *keyv1alpha1.EncryptionContext) { c.Domain = "x" },
		"installation": func(c *keyv1alpha1.EncryptionContext) { c.Installation = "x" },
		"scope":        func(c *keyv1alpha1.EncryptionContext) { c.Scope = "x" },
		"purpose":      func(c *keyv1alpha1.EncryptionContext) { c.Purpose = "x" },
		"generation":   func(c *keyv1alpha1.EncryptionContext) { c.Generation = 2 },
	} {
		other := ec(1)
		change(other)
		_, err := c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "root", Context: other, Blob: blob}))
		wantRefusal(t, name, err, connect.CodeInvalidArgument, "blob")
	}
}

func TestWhatIsRefusedBeforeAnyCall(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	decls := []purpose.Declaration{rootDecl("minter", purpose.Encrypt), rootDecl("server", purpose.Decrypt)}
	_, c := start(t, options(p, decls, s.addr))
	ctx := t.Context()

	_, err := c.Decrypt(ctx, connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "minter", Context: ec(1), Blob: []byte("x")}))
	wantRefusal(t, "a minter decrypts", err, connect.CodeInvalidArgument, "purpose")
	_, err = c.Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "server", Context: ec(1), Plaintext: []byte("x")}))
	wantRefusal(t, "a server encrypts", err, connect.CodeInvalidArgument, "purpose")
	_, err = c.GenerateDataKey(ctx, connect.NewRequest(&keyv1alpha1.GenerateDataKeyRequest{Purpose: "server", Context: ec(1), Spec: "AES-256"}))
	wantRefusal(t, "a server makes a data key", err, connect.CodeInvalidArgument, "purpose")
	_, err = c.GenerateDataKeyPairWithoutPlaintext(ctx, connect.NewRequest(&keyv1alpha1.GenerateDataKeyPairWithoutPlaintextRequest{Purpose: "server", Context: ec(1), Spec: "P-256"}))
	wantRefusal(t, "a server makes a pair", err, connect.CodeInvalidArgument, "purpose")
	_, err = c.Sign(ctx, connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "server", Algorithm: "ES256", Digest: make([]byte, 32)}))
	wantRefusal(t, "a signature", err, connect.CodeFailedPrecondition, "algorithm")
	_, err = c.Ecdh(ctx, connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: "server"}))
	wantRefusal(t, "an agreement", err, connect.CodeFailedPrecondition, "algorithm")
	_, err = c.PublicKey(ctx, connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "server"}))
	wantRefusal(t, "a public key", err, connect.CodeFailedPrecondition, "algorithm")
	if n := s.calls.Load(); n != 0 {
		t.Errorf("the service was asked %d times", n)
	}

	res, err := c.Capabilities(ctx, connect.NewRequest(&keyv1alpha1.CapabilitiesRequest{}))
	if err != nil || !slices.Equal(res.Msg.Algorithms, []string{"ROOT"}) || res.Msg.Attests || res.Msg.Store != "key-service" {
		t.Fatalf("capabilities: %v %v", res, err)
	}
}

func TestSettingsThatAreRefused(t *testing.T) {
	p := newPKI(t)
	good := options(p, both, "seal.example:8443")
	if _, err := service.New(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*service.Options){
		"no address":                  func(o *service.Options) { o.Addresses = nil },
		"an address twice":            func(o *service.Options) { o.Addresses = []string{down, down} },
		"http to another host":        func(o *service.Options) { o.Addresses = []string{"http://192.0.2.1:80"} },
		"http to a name":              func(o *service.Options) { o.Addresses = []string{"http://localhost:80"} },
		"http without a port":         func(o *service.Options) { o.Addresses = []string{"http://127.0.0.1"} },
		"a path in the address":       func(o *service.Options) { o.Addresses = []string{"https://seal.example:1/v1"} },
		"a user in the address":       func(o *service.Options) { o.Addresses = []string{"https://u:p@seal.example:1"} },
		"a relative socket":           func(o *service.Options) { o.Addresses = []string{"unix:s"} },
		"no port":                     func(o *service.Options) { o.Addresses = []string{"seal.example"} },
		"no CA":                       func(o *service.Options) { o.CAFile = "" },
		"no sign-in":                  func(o *service.Options) { o.TokenFile = "" },
		"a certificate without a key": func(o *service.Options) { o.CertFile = "c" },
		"a signing purpose": func(o *service.Options) {
			o.Purposes = []purpose.Declaration{{Name: "s", Algorithm: purpose.ES256}}
		},
		"no seal purpose":     func(o *service.Options) { o.SealPurpose = "" },
		"a seal purpose word": func(o *service.Options) { o.SealPurpose = "No" },
		"a scope with space":  func(o *service.Options) { o.ScopePrefix = "a " },
		"a target of nothing": func(o *service.Options) { o.Targets = map[string]service.Target{"x": {}} },
		"one scope for two": func(o *service.Options) {
			o.Purposes = []purpose.Declaration{rootDecl("a"), rootDecl("b")}
			o.Targets = map[string]service.Target{"b": {Scope: "a"}}
		},
		"a proof of a minter": func(o *service.Options) { o.Proofs = map[string]string{"root": "f"} },
		"less than no calls":  func(o *service.Options) { o.MaxCalls = -1 },
		"less than no opens":  func(o *service.Options) { o.MaxBatch = -1 },
		"65 opens in a call":  func(o *service.Options) { o.MaxBatch = 65 },
	} {
		o := good
		change(&o)
		if _, err := service.New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTheNextAddress(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	good := serve(t, p, f)
	// bad serves the same keys as good: two addresses of one service.
	bad := serve(t, p, &fake{keys: f.keys})
	_, first := start(t, options(p, both, good.addr))
	blob, err := encrypt(t.Context(), first, 1, "key")
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	next := map[string]func(http.ResponseWriter, *http.Request) bool{
		"down":   nil,
		"locked": answer(connect.CodeFailedPrecondition, "locked"),
		"keys":   answer(connect.CodeUnavailable, "keys"),
		"store":  answer(connect.CodeUnavailable, "store"),
		"a proxy": func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		},
		"slow": func(_ http.ResponseWriter, r *http.Request) bool {
			// The body is read first, so that the server sees the caller go.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return true
		},
	}
	for name, fault := range next {
		addr := bad.addr
		if name == "down" {
			addr = down
		}
		bad.setFault(fault)
		o := options(p, both, addr, good.addr)
		o.TryTimeout = tryTime(name, 3*time.Second)
		_, c := start(t, o)
		before := good.opens.Load()
		if got, err := decrypt(t.Context(), c, 1, blob); err != nil || got != "key" {
			t.Errorf("%s: %q %v", name, got, err)
		}
		// The address that answered is asked first the next time.
		asked := bad.calls.Load()
		if _, err := decrypt(t.Context(), c, 1, blob); err != nil || bad.calls.Load() != asked || good.opens.Load() != before+2 {
			t.Errorf("%s: the address that cannot serve is asked again (%v)", name, err)
		}
	}

	// Alone, each says what it is.
	for name, want := range map[string]struct {
		code   connect.Code
		reason string
	}{
		"down":    {connect.CodeUnavailable, "store"},
		"locked":  {connect.CodeFailedPrecondition, "locked"},
		"keys":    {connect.CodeFailedPrecondition, "locked"},
		"store":   {connect.CodeUnavailable, "store"},
		"a proxy": {connect.CodeUnavailable, "store"},
		"slow":    {connect.CodeUnavailable, "slow"},
	} {
		addr := bad.addr
		if name == "down" {
			addr = down
		}
		bad.setFault(next[name])
		o := options(p, both, addr)
		o.TryTimeout = tryTime(name, 500*time.Millisecond)
		_, c := start(t, o)
		_, err := decrypt(t.Context(), c, 1, blob)
		wantRefusal(t, name, err, want.code, want.reason)
	}

	// Locked says more than not reached, in either order.
	bad.setFault(next["locked"])
	for _, order := range [][]string{{bad.addr, down}, {down, bad.addr}} {
		_, c := start(t, options(p, both, order...))
		_, err := decrypt(t.Context(), c, 1, blob)
		wantRefusal(t, "locked and down", err, connect.CodeFailedPrecondition, "locked")
	}
}

// tryTime is the time of a try of a case of TestTheNextAddress: slow where the address does not answer, and else long enough that a
// loaded machine is not taken for one that does not.
func tryTime(name string, slow time.Duration) time.Duration {
	if name == "slow" {
		return slow
	}
	return time.Minute
}

func TestARefusalIsFinal(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	refusing := serve(t, p, f)
	other := serve(t, p, newFake())
	_, first := start(t, options(p, both, refusing.addr, other.addr))
	ctx := t.Context()
	blob, err := encrypt(ctx, first, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	_, err = decrypt(ctx, first, 2, blob)
	wantRefusal(t, "does not open", err, connect.CodeInvalidArgument, "blob")
	if n := other.calls.Load(); n != 0 {
		t.Errorf("does not open: the other address was asked %d times", n)
	}
	for name, tc := range map[string]struct {
		fault  func(http.ResponseWriter, *http.Request) bool
		code   connect.Code
		reason string
	}{
		"no right":   {answer(connect.CodePermissionDenied, "rule"), connect.CodePermissionDenied, "denied"},
		"no token":   {answer(connect.CodeUnauthenticated, "token"), connect.CodePermissionDenied, "denied"},
		"no purpose": {answer(connect.CodeInvalidArgument, "purpose"), connect.CodeFailedPrecondition, "store"},
		"internal":   {answer(connect.CodeInternal, "wrap"), connect.CodeInternal, "store"},
		"an answer that is none": {func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "application/proto")
			_, _ = w.Write([]byte("\xff\xff\xff not a message"))
			return true
		}, connect.CodeInternal, "store"},
		"an empty answer": {func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "application/proto")
			return true
		}, connect.CodeInternal, "store"},
	} {
		f.setFault(tc.fault)
		_, c := start(t, options(p, both, refusing.addr, other.addr))
		_, err := decrypt(ctx, c, 1, blob)
		wantRefusal(t, name+": decrypt", err, tc.code, tc.reason)
		_, err = encrypt(ctx, c, 1, "key")
		wantRefusal(t, name+": encrypt", err, tc.code, tc.reason)
		if n := other.calls.Load(); n != 0 {
			t.Errorf("%s: the other address was asked %d times", name, n)
		}
	}
}

// A redirect would carry the token and the key material to an address that was not given.
func TestNoRedirectIsFollowed(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	other := serve(t, p, newFake())
	f.setFault(func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, "https://"+other.addr+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // the test's own redirect
		return true
	})
	_, c := start(t, options(p, both, s.addr))
	_, err := encrypt(t.Context(), c, 1, "key")
	wantRefusal(t, "a redirect", err, connect.CodeUnavailable, "store")
	// The dialer of socket.DialTLS would send a followed redirect to the same address: it is asked once.
	if other.calls.Load() != 0 || f.calls.Load() != 1 {
		t.Errorf("%d calls to the other address, %d to the first", other.calls.Load(), f.calls.Load())
	}
}

// standStill gives the driver a clock that stands still but for the waits that it is told of: a stall of the machine is no time waited.
// The func it returns moves the clock on.
func standStill(svc *service.Service) func(time.Duration) {
	started := time.Now()
	var passed atomic.Int64
	svc.SetClock(func() time.Time { return started.Add(time.Duration(passed.Load())) })
	return func(d time.Duration) { passed.Add(int64(d)) }
}

// Nothing here waits for the machine: the waits are counted by a clock of the test, a try has a minute, and without TLS a ping has as
// long for its answer.
func TestTooMany(t *testing.T) {
	p := newPKI(t)
	f, second := newFake(), newFake()
	address := "http://" + loopback(t, f.handler())
	otherAddress := "http://" + loopback(t, second.handler())
	var waits []time.Duration
	var mu sync.Mutex
	// A fresh driver for each case: the time that a service named is kept.
	fresh := func() keyv1alpha1connect.KeyStoreServiceClient {
		o := options(p, both, address, otherAddress)
		o.TryTimeout = time.Minute
		svc, c := start(t, o)
		pass := standStill(svc)
		svc.SetSleep(func(_ context.Context, d time.Duration) error {
			mu.Lock()
			defer mu.Unlock()
			waits = append(waits, d)
			pass(d)
			return nil
		})
		waits = nil
		return c
	}
	limited := func(times int, header string) func(http.ResponseWriter, *http.Request) bool {
		var n int
		return func(w http.ResponseWriter, _ *http.Request) bool {
			mu.Lock()
			defer mu.Unlock()
			if n++; n > times {
				return false
			}
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
	}

	// The waits are what is left of the named time, so a little under it, and up to a quarter more.
	c := fresh()
	f.setFault(limited(2, "4"))
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 2 || waits[0] < 4*time.Second || waits[0] > 5*time.Second+time.Millisecond {
		t.Errorf("the named time of 4s: waited %v", waits)
	}

	c = fresh()
	f.setFault(limited(2, ""))
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 2 || waits[0] < 500*time.Millisecond || waits[1] < time.Second || waits[1] > 2*time.Second {
		t.Errorf("no time named: waited %v", waits)
	}

	// A named time of one minute is waited for: the limit is compared before the random part is added.
	for range 20 {
		c = fresh()
		f.setFault(limited(1, "60"))
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatalf("Retry-After: 60: %v", err)
		}
	}

	// The contract's own code, and the end of the tries.
	c = fresh()
	f.setFault(answer(connect.CodeResourceExhausted, "busy"))
	before := f.calls.Load()
	_, err := encrypt(t.Context(), c, 1, "key")
	wantRefusal(t, "always busy", err, connect.CodeResourceExhausted, "busy")
	if len(waits) != 5 || f.calls.Load()-before != 6 {
		t.Errorf("always busy: %d waits, %d calls", len(waits), f.calls.Load()-before)
	}

	// A wait past the caller's deadline, or past a minute, is not begun.
	for name, header := range map[string]string{"past the deadline": "60", "past a minute": "3600"} {
		c = fresh()
		f.setFault(limited(100, header))
		ctx := t.Context()
		if header == "60" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
		}
		_, err := encrypt(ctx, c, 1, "key")
		wantRefusal(t, name, err, connect.CodeResourceExhausted, "busy")
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Meta().Get("Retry-After") == "" {
			t.Errorf("%s: the answer names no time: %v", name, err)
		}
		if len(waits) != 0 {
			t.Errorf("%s: waited %v", name, waits)
		}
	}
	if n := second.calls.Load(); n != 0 {
		t.Errorf("another address was asked %d times after \"too many\"", n)
	}
}

// waiting waits until the condition holds, so that no test sleeps a fixed time for another goroutine.
func waiting(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not in 10s", what)
		}
	}
}

func TestOpensAreGathered(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.MaxCalls = 2
	o.TryTimeout = 30 * time.Second
	_, c := start(t, o)
	ctx := t.Context()
	const n = 150
	blobs := make([][]byte, n)
	for i := range blobs {
		b, err := encrypt(ctx, c, uint64(i), "key")
		if err != nil {
			t.Fatal(err)
		}
		blobs[i] = b
	}
	blobs[70] = bytes.Clone(blobs[70])
	blobs[70][len(blobs[70])-1] ^= 1

	// A single open goes at once, alone.
	if got, err := decrypt(ctx, c, 0, blobs[0]); err != nil || got != "key" || !slices.Equal(f.batches, []int{1}) {
		t.Fatalf("one open: %q %v %v", got, err, f.batches)
	}

	hold := make(chan struct{})
	f.mu.Lock()
	f.hold, f.batches = hold, nil
	f.mu.Unlock()
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := func(i int) {
		wg.Go(func() { _, errs[i] = decrypt(ctx, c, uint64(i), blobs[i]) }) //nolint:gosec // a small index
	}
	// The first two take the two calls; the rest wait.
	start(0)
	waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
	start(1)
	waiting(t, "the second call", func() bool { return f.out.Load() == 2 })
	for i := 2; i < n; i++ {
		start(i)
	}
	// Give the rest the time to be queued; a late one only makes one call more.
	time.Sleep(300 * time.Millisecond)
	close(hold)
	wg.Wait()

	for i, err := range errs {
		if i == 70 {
			wantRefusal(t, "the changed blob", err, connect.CodeInvalidArgument, "blob")
		} else if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
	}
	// 148 that waited: ten calls, and the halves of the one that held the changed blob.
	if largest := slices.Max(f.batches); largest != service.DefaultMaxBatch || len(f.batches) > 30 {
		t.Errorf("gathered into %d calls, the largest of %d: %v", len(f.batches), largest, f.batches)
	}
	if most := f.most.Load(); most > 2 {
		t.Errorf("%d calls at once, the most is 2", most)
	}
}

func TestACallerThatLeavesTheQueue(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.MaxCalls = 1
	_, c := start(t, o)
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	var first error
	var wg sync.WaitGroup
	wg.Go(func() { _, first = decrypt(t.Context(), c, 1, blob) })
	waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = decrypt(ctx, c, 1, blob)
	if connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Errorf("the one that waited: %v", err)
	}
	close(hold)
	wg.Wait()
	if first != nil {
		t.Errorf("the one in the call: %v", first)
	}
}

func TestTheTokenIsReadAtEachCall(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	_, c := start(t, options(p, both, s.addr))
	for _, token := range []string{"first", "second"} {
		sockettest.WriteFile(t, p.token, []byte(token+"\n"))
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(s.tokens, []string{"Bearer first", "Bearer second"}) {
		t.Fatalf("sent %q", s.tokens)
	}
	if err := os.Remove(p.token); err != nil {
		t.Fatal(err)
	}
	_, err := encrypt(t.Context(), c, 1, "key")
	wantRefusal(t, "no token file", err, connect.CodeUnavailable, "store")
}

func TestACertificateThatChanges(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	other := serve(t, p, &fake{keys: f.keys})
	svc, c := start(t, options(p, both, s.addr, other.addr))
	ask := func(what string) {
		t.Helper()
		svc.Close() // the next call dials again
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	ask("at first")
	s.cert.Store(certificate(t, p.ca))
	ask("another certificate of the same authority")
	if other.calls.Load() != 0 {
		t.Fatal("the first address no longer serves")
	}
	s.cert.Store(certificate(t, sockettest.NewCA(t, "another CA")))
	s.srv.CloseClientConnections()
	ask("a certificate of another authority")
	if other.calls.Load() != 1 {
		t.Fatalf("the second address was asked %d times", other.calls.Load())
	}
}

// The client certificate is read again by socket.DialTLS, every 30 seconds.
func TestAClientCertificateThatChanges(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the certificate to be read again")
	}
	t.Parallel()
	p := newPKI(t)
	s := serve(t, p, newFake())
	dir := t.TempDir()
	o := options(p, both, s.addr)
	o.TokenFile, o.CertFile, o.KeyFile = "", filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	first := p.ca.Issue(t, sockettest.Leaf{Client: true})
	first.Write(t, o.CertFile, o.KeyFile)
	svc, c := start(t, o)
	sends := func(what string, want sockettest.Pair) {
		t.Helper()
		svc.Close() // the next call makes a new connection
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := s.client.Load(); got == nil || !got.Equal(want.Cert) {
			t.Fatalf("%s: the server saw another client certificate", what)
		}
	}
	sends("at first", first)
	next := p.ca.Issue(t, sockettest.Leaf{Client: true})
	next.Write(t, o.CertFile, o.KeyFile)
	time.Sleep(31 * time.Second)
	sends("after the files changed", next)
}

// The CA file is read again by socket.DialTLS, every 30 seconds.
func TestATrustFileThatChanges(t *testing.T) {
	if testing.Short() {
		t.Skip("waits half a minute")
	}
	t.Parallel()
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	old, err := os.ReadFile(p.ca.File())
	if err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(t.TempDir(), "ca.pem")
	sockettest.WriteFile(t, trust, old)
	o := options(p, both, s.addr)
	o.CAFile = trust
	svc, c := start(t, o)
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	next := sockettest.NewCA(t, "another CA")
	s.cert.Store(certificate(t, next))
	fresh, err := os.ReadFile(next.File())
	if err != nil {
		t.Fatal(err)
	}
	sockettest.WriteFile(t, trust, fresh)
	time.Sleep(31 * time.Second)
	svc.Close()
	s.srv.CloseClientConnections()
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatalf("after the trust file changed: %v", err)
	}
}

func TestLoopbackAndUNIXWithoutTLS(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	dir, err := os.MkdirTemp("", "ks") // a UNIX socket path is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- socket.Serve(ctx, socket.Config{Socket: path}, "/", f.handler()) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	waiting(t, "the socket", func() bool { _, err := os.Stat(path); return err == nil })

	loop := &http.Server{Handler: f.handler(), Protocols: new(http.Protocols), ReadHeaderTimeout: time.Second}
	loop.Protocols.SetUnencryptedHTTP2(true)
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = loop.Serve(ln) }()
	t.Cleanup(func() { _ = loop.Close() })

	for _, address := range []string{"unix:" + path, "http://" + ln.Addr().String()} {
		o := options(p, both, address)
		o.CAFile = ""
		_, c := start(t, o)
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		o.TokenFile = ""
		_, c = start(t, o)
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Fatalf("%s without a token: %v", address, err)
		}
	}
	if !slices.Contains(f.tokens, "Bearer first") || !slices.Contains(f.tokens, "") {
		t.Errorf("sent %q", f.tokens)
	}
}

func TestCheck(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	minter := []purpose.Declaration{rootDecl("root", purpose.Encrypt)}
	server := []purpose.Declaration{rootDecl("root", purpose.Decrypt)}
	check := func(o service.Options) error {
		svc, err := service.New(o)
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Close()
		return svc.Check(t.Context())
	}
	only := func(right string) {
		f.setRights(func(op, _, _ string) error {
			if op != right {
				return refusal.New(connect.CodePermissionDenied, "rule", "")
			}
			return nil
		})
	}

	// Each role needs its own right and no other.
	only("seal")
	if err := check(options(p, minter, s.addr)); err != nil {
		t.Errorf("a minter: %v", err)
	}
	mint, _ := start(t, options(p, minter, s.addr))
	blob, err := mint.Proof(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	proof := filepath.Join(t.TempDir(), "proof")
	sockettest.WriteFile(t, proof, blob)
	for name, decls := range map[string][]purpose.Declaration{"server": server, "both": both} {
		if err := check(options(p, decls, s.addr)); err == nil || errors.Is(err, service.ErrUnavailable) {
			t.Errorf("%s without the right to open: %v", name, err)
		}
	}
	only("open")
	if err := check(options(p, server, s.addr)); err != nil {
		t.Errorf("a server: %v", err)
	}
	proven := options(p, server, s.addr)
	proven.Proofs = map[string]string{"root": proof}
	if err := check(proven); err != nil {
		t.Errorf("a server with a proof: %v", err)
	}
	if err := check(options(p, minter, s.addr)); err == nil || errors.Is(err, service.ErrUnavailable) {
		t.Errorf("a minter without the right to seal: %v", err)
	}
	f.setRights(nil)

	// Another root than the proof's.
	other := proven
	other.ScopePrefix = "other."
	if err := check(other); err == nil || errors.Is(err, service.ErrUnavailable) {
		t.Errorf("another scope: %v", err)
	}
	unknown := options(p, both, s.addr)
	unknown.SealPurpose = "unknown"
	if err := check(unknown); err == nil || errors.Is(err, service.ErrUnavailable) {
		t.Errorf("a seal purpose that the service does not have: %v", err)
	}

	// Away is apart from wrong.
	if err := check(options(p, both, down)); !errors.Is(err, service.ErrUnavailable) {
		t.Errorf("down: %v", err)
	}
	for name, fault := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"locked": answer(connect.CodeUnavailable, "keys"),
		"busy": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		},
	} {
		f.setFault(fault)
		if err := check(options(p, both, s.addr)); !errors.Is(err, service.ErrUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	f.setFault(nil)
	wrong := options(p, both, s.addr)
	wrong.CAFile = sockettest.NewCA(t, "another CA").File()
	if err := check(wrong); err == nil || errors.Is(err, service.ErrUnavailable) {
		t.Errorf("a wrong CA file: %v", err)
	}
	// No error names an address.
	if err := check(options(p, both, down)); strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("an address in an error: %v", err)
	}
}

func TestEnsure(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	o := options(p, both, s.addr)
	_, c := start(t, o)
	ensure := func(algorithm string) error {
		_, err := c.Ensure(t.Context(), connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: "root", Algorithm: algorithm}))
		return err
	}
	if err := ensure("ROOT"); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, "another algorithm", ensure("ES256"), connect.CodeFailedPrecondition, "algorithm")
	o.SealPurpose = "unknown"
	_, c = start(t, o)
	wantRefusal(t, "no such seal purpose", ensure("ROOT"), connect.CodeNotFound, "absent")
}

func TestTheEntryAndKeyMaterial(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	reg := driver.NewRegistry[keyv1alpha1connect.KeyStoreServiceClient]()
	if err := reg.Add(service.Entry()); err != nil {
		t.Fatal(err)
	}
	settings := driver.Settings{
		"addresses": []any{s.addr}, "caFile": p.ca.File(), "tokenFile": p.token, "sealPurpose": "pairs",
		"purposes": []any{map[string]any{"name": "root", "algorithm": "ROOT", "operations": []any{"encrypt", "decrypt"}}},
	}
	client, stop, err := reg.Open(t.Context(), service.EntryName, settings, driver.Require{Purposes: []string{"root"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, err := encrypt(t.Context(), client, 1, "key"); err != nil {
		t.Fatal(err)
	}
	if !service.BringsKeyMaterial(both) || service.BringsKeyMaterial([]purpose.Declaration{rootDecl("r")}) {
		t.Error("BringsKeyMaterial")
	}
}
