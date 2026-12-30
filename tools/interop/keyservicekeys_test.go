package interop

// What a real seal block says of the root of its data keys is about one key: the driver atoom.id/key/service parts a gathered call by
// key, so that the opens under a key that the block holds still succeed. The test is here for the same reason as the others.

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/common/call"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	"atoom.id/key/software"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// faultyRoot is a root that answers for the keys of one scope with a fault.
type faultyRoot struct {
	keyv1alpha1connect.KeyStoreServiceClient
	fault *atomic.Pointer[func(*keyv1alpha1.DecryptResponse) error]
	scope string
}

func (r faultyRoot) Decrypt(ctx context.Context, req *connect.Request[keyv1alpha1.DecryptRequest]) (*connect.Response[keyv1alpha1.DecryptResponse], error) {
	res, err := r.KeyStoreServiceClient.Decrypt(ctx, req)
	if f := r.fault.Load(); err == nil && f != nil && req.Msg.GetContext().GetScope() == r.scope {
		if err := (*f)(res.Msg); err != nil {
			return nil, err
		}
	}
	return res, err
}

func TestAnAnswerOfARealBlockAboutOneKeyStaysWithIt(t *testing.T) {
	for name, fault := range map[string]func(*keyv1alpha1.DecryptResponse) error{
		"the root refuses it": func(*keyv1alpha1.DecryptResponse) error {
			return connect.NewError(connect.CodePermissionDenied, nil)
		},
		"the root is away": func(*keyv1alpha1.DecryptResponse) error {
			return connect.NewError(connect.CodeUnavailable, nil)
		},
		"another root": func(res *keyv1alpha1.DecryptResponse) error {
			res.KeyId = "another"
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) { oneKeyOfARealBlock(t, fault) })
	}
}

func oneKeyOfARealBlock(t *testing.T, fault func(*keyv1alpha1.DecryptResponse) error) {
	s := newKeyService(t)
	s.listen(t, 0)

	rootDecls := seal.KeyPurposesUnderRoot("", "", sealPurposes)
	given := map[string]software.Key{}
	for _, d := range rootDecls {
		k, err := software.NewKey(d.Algorithm)
		if err != nil {
			t.Fatal(err)
		}
		given[d.Name] = k
	}
	driver, err := software.New(software.Options{Purposes: rootDecls, Keys: given, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	khc, kstop := socket.InProcess(driver.Handler())
	t.Cleanup(kstop)
	var broken atomic.Pointer[func(*keyv1alpha1.DecryptResponse) error]
	root := faultyRoot{keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...), &broken, "site-1.there"}

	// gate holds the next call that reaches the block, when there is one to hold.
	var gate atomic.Pointer[chan struct{}]
	held := make(chan struct{}, 1)
	// block makes a new block, with no data key in memory.
	block := func() {
		b, err := seal.New(context.Background(), seal.Options{
			Keys: root, Items: s.items, Purposes: sealPurposes, Installation: "key-service", DataKeys: seal.DataKeysUnderRoot,
			Rules: seal.AllowAll(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Close)
		_, inner := b.Handler()
		h := counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if g := gate.Swap(nil); g != nil {
				held <- struct{}{}
				<-*g
			}
			inner.ServeHTTP(w, r)
		}), &s.calls)
		s.block.Store(&h)
	}
	block()

	token := filepath.Join(t.TempDir(), "token")
	sockettest.WriteFile(t, token, []byte(s.issuer.Mint(t, sockettest.Token{Claims: s.issuer.Claims("seal", "ns1", "host", time.Now())})))
	decls := []purpose.Declaration{
		{Name: "here", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}},
		{Name: "there", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}},
	}
	svc, err := service.New(service.Options{
		Addresses: []string{s.address}, CAFile: s.ca.File(), TokenFile: token, SealPurpose: sealPurpose, ScopePrefix: "site-1.",
		Purposes: decls, MaxCalls: 1, TryTimeout: 30 * time.Second, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	if err := checked(t, svc); err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(svc.Handler())
	t.Cleanup(stop)
	c := keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...)

	blobs := map[string][]byte{}
	for _, d := range decls {
		res, err := c.Encrypt(t.Context(), connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: d.Name, Context: keyContext("s"), Plaintext: []byte("k")}))
		if err != nil {
			t.Fatal(err)
		}
		blobs[d.Name] = res.Msg.GetBlob()
	}
	open := func(name string) error {
		_, err := c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: name, Context: keyContext("s"), Blob: blobs[name]}))
		return err
	}

	// The two that wait behind a held call go together when both wait before it is let go, which nothing outside the driver shows: the
	// calls of the block say whether they did (the held one, the gathered one and its two parts), and else it is tried again.
	for attempt := 1; attempt <= 10; attempt++ {
		broken.Store(nil)
		block()
		if err := open("here"); err != nil { // the block holds this key from now on
			t.Fatal(err)
		}
		broken.Store(&fault)
		release := make(chan struct{})
		gate.Store(&release)
		before := s.calls.Load()
		var wg sync.WaitGroup
		var first, good, bad error
		wg.Go(func() { first = open("here") })
		<-held
		wg.Go(func() { good = open("here") })
		wg.Go(func() { bad = open("there") })
		time.Sleep(time.Duration(attempt) * 20 * time.Millisecond)
		close(release)
		wg.Wait()
		if first != nil || good != nil || bad == nil {
			t.Fatalf("the held one: %v; the good one: %v; the other: %v", first, good, bad)
		}
		if s.calls.Load()-before == 4 {
			return
		}
	}
	t.Fatal("the two opens never went together")
}
