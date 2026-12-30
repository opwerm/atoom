package interop

// The seal block over the key driver atoom.id/key/openbao, against a real OpenBao. A block may not require a driver and a driver may not
// require a block (tools/isolation), so the test is here for the same reason as the others.
//
// The OpenBao is a throwaway one in dev mode that key/openbao/conformance.sh starts on a loopback port: ATOOM_OPENBAO_ADDR is its address
// and ATOOM_OPENBAO_TOKEN its root token, with which a test makes its engine, its keys and its tokens as a deployment would. The driver
// itself runs with a token that has the smallest policy. Without the variables the tests are skipped, and fail under
// ATOOM_REQUIRE_OPENBAO=1. Never point them at a server that is in use.
//
// Between the driver and OpenBao stands a proxy of the test, which counts the requests and can take the server away.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealconformance "atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/call"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/openbao"
	"atoom.id/key/purpose"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"

	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// The states of the proxy before OpenBao.
const (
	baoThere = iota
	baoDown  // the connection is closed with no answer
	baoHangs // no answer until the caller gives up
)

// baoServer is one test's part of the throwaway OpenBao: an engine of its own, and the proxy that the driver talks to.
type baoServer struct {
	addr, root, mount string
	proxy             string
	state             atomic.Int32

	mu    sync.Mutex
	calls map[string]int // by "METHOD first-part-of-the-path-in-the-engine", or the path outside it
}

func newBaoServer(t *testing.T) *baoServer {
	t.Helper()
	addr, token := os.Getenv("ATOOM_OPENBAO_ADDR"), os.Getenv("ATOOM_OPENBAO_TOKEN")
	if addr == "" || token == "" {
		if os.Getenv("ATOOM_REQUIRE_OPENBAO") != "" {
			t.Fatal("ATOOM_REQUIRE_OPENBAO is set, and ATOOM_OPENBAO_ADDR or ATOOM_OPENBAO_TOKEN is not")
		}
		t.Skip("no throwaway OpenBao: key/openbao/conformance.sh starts one")
	}
	if !strings.HasPrefix(addr, "http://127.0.0.1:") {
		t.Fatal("ATOOM_OPENBAO_ADDR is not on 127.0.0.1: these tests run against a throwaway server of their own only")
	}
	s := &baoServer{addr: addr, root: token, mount: fmt.Sprintf("s%d", time.Now().UnixNano()), calls: map[string]int{}}
	s.admin(t, http.MethodPost, "sys/mounts/"+s.mount, map[string]any{"type": "transit"})
	target, err := url.Parse(addr)
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	end := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := strings.TrimPrefix(r.URL.Path, "/v1/")
		if rest, ok := strings.CutPrefix(what, s.mount+"/"); ok {
			what, _, _ = strings.Cut(rest, "/")
		}
		s.mu.Lock()
		s.calls[r.Method+" "+what]++
		s.mu.Unlock()
		switch s.state.Load() {
		case baoDown:
			panic(http.ErrAbortHandler)
		case baoHangs:
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-end:
			}
			panic(http.ErrAbortHandler)
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { close(end); front.Close() })
	s.proxy = front.URL
	return s
}

// count is the requests since the last count, and starts again.
func (s *baoServer) count() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := maps.Clone(s.calls)
	clear(s.calls)
	return out
}

// admin is one request with the root token, past the proxy; it fails the test unless OpenBao takes it.
func (s *baoServer) admin(t *testing.T, method, path string, body any) map[string]any {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, s.addr+"/v1/"+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", s.root)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// makeKeys makes the key atoom-<purpose> of each purpose, as a deployment does.
func (s *baoServer) makeKeys(t *testing.T, decls []purpose.Declaration) {
	t.Helper()
	types := map[string]string{purpose.ES384: "ecdsa-p384", purpose.ES256: "ecdsa-p256", purpose.RS256: "rsa-2048", purpose.ROOT: "aes256-gcm96"}
	for _, d := range decls {
		s.admin(t, http.MethodPost, s.mount+"/keys/atoom-"+d.Name, map[string]any{"type": types[d.Algorithm]})
	}
}

// policy writes the smallest policy of a declaration, the one of the driver's README, and returns its name.
func (s *baoServer) policy(t *testing.T, decls []purpose.Declaration) string {
	t.Helper()
	paths := map[string]string{}
	for _, d := range decls {
		key := s.mount + "/%s/atoom-" + d.Name
		paths[fmt.Sprintf(key, "keys")] = "read"
		if d.Allows(purpose.Sign) {
			paths[fmt.Sprintf(key, "sign")] = "update"
		}
		if d.Allows(purpose.Encrypt) {
			paths[fmt.Sprintf(key, "encrypt")] = "update"
		}
		if d.Allows(purpose.Encrypt) || d.Allows(purpose.DataKey) {
			paths[fmt.Sprintf(key, "datakey/plaintext")] = "update"
		}
		if d.Allows(purpose.Decrypt) {
			paths[fmt.Sprintf(key, "decrypt")] = "update"
		}
	}
	var text strings.Builder
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		fmt.Fprintf(&text, "path %q { capabilities = [%q] }\n", p, paths[p])
	}
	name := fmt.Sprintf("p-%s-%d", s.mount, time.Now().UnixNano())
	s.admin(t, http.MethodPut, "sys/policies/acl/"+name, map[string]any{"policy": text.String()})
	return name
}

// tokenFile writes a new token with the smallest policy, which lives for ttl, to path.
func (s *baoServer) tokenFile(t *testing.T, path string, decls []purpose.Declaration, ttl string) {
	t.Helper()
	res := s.admin(t, http.MethodPost, "auth/token/create", map[string]any{
		"policies": []string{s.policy(t, decls)}, "no_default_policy": true, "ttl": ttl, "explicit_max_ttl": ttl,
	})
	if err := os.WriteFile(path, []byte(res["auth"].(map[string]any)["client_token"].(string)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *baoServer) options(decls []purpose.Declaration) openbao.Options {
	return openbao.Options{Address: s.proxy, Mount: s.mount, Purposes: decls, Logger: slog.New(slog.DiscardHandler)}
}

// driver is the driver of one process, in memory. It reads no key until a call needs it.
func (s *baoServer) driver(t *testing.T, o openbao.Options) keyv1alpha1connect.KeyStoreServiceClient {
	t.Helper()
	svc, err := openbao.New(o)
	if err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(svc.Handler())
	t.Cleanup(stop)
	return keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...)
}

// served is a driver with a token of its own for decls.
func (s *baoServer) served(t *testing.T, decls []purpose.Declaration) keyv1alpha1connect.KeyStoreServiceClient {
	t.Helper()
	o := s.options(decls)
	o.TokenFile = filepath.Join(t.TempDir(), "token")
	s.tokenFile(t, o.TokenFile, decls, "1h")
	return s.driver(t, o)
}

func memoryItems(t *testing.T) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	store, err := memory.New(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(store.Handler())
	t.Cleanup(stop)
	return storev1alpha1connect.NewItemServiceClient(hc, "http://store", call.ClientOptions()...)
}

// items are the keys of the block's items under a prefix, in order.
func items(t *testing.T, c storev1alpha1connect.ItemServiceClient, prefix string) []string {
	t.Helper()
	res, err := c.Query(t.Context(), connect.NewRequest(&storev1alpha1.QueryRequest{Prefix: []byte(prefix), PageSize: 500, Linearizable: true}))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range res.Msg.GetItems() {
		out = append(out, string(it.GetKey()))
	}
	slices.Sort(out)
	return out
}

var openBaoPurposes = []seal.Purpose{{Name: "sessions", Use: seal.UseSeal, Code: 1}, {Name: "lookup", Use: seal.UseMac}}

func startUnderRoot(t *testing.T, keys keyv1alpha1connect.KeyStoreServiceClient, store storev1alpha1connect.ItemServiceClient, purposes []seal.Purpose) *seal.Block {
	t.Helper()
	b, err := seal.New(t.Context(), seal.Options{
		Keys: keys, Items: store, Purposes: purposes, Rules: seal.AllowAll(), Installation: "app", DataKeys: seal.DataKeysUnderRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func sealValue(t *testing.T, b *seal.Block, scope, value string) []byte {
	t.Helper()
	env, err := trySeal(t.Context(), b, scope, value)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func trySeal(ctx context.Context, b *seal.Block, scope, value string) ([]byte, error) {
	res, err := b.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: "sessions", Scope: scope, Address: []string{"a"}, Plaintext: []byte(value)}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetEnvelope(), nil
}

func tryOpen(ctx context.Context, b *seal.Block, scope string, envelope []byte) (string, error) {
	res, err := b.Open(ctx, connect.NewRequest(&sealv1alpha1.OpenRequest{Items: []*sealv1alpha1.OpenItem{
		{Purpose: "sessions", Scope: scope, Address: []string{"a"}, Envelope: envelope},
	}}))
	if err != nil {
		return "", err
	}
	return string(res.Msg.GetPlaintexts()[0]), nil
}

func openValue(t *testing.T, b *seal.Block, scope string, envelope []byte, want string) {
	t.Helper()
	got, err := tryOpen(t.Context(), b, scope, envelope)
	if err != nil {
		t.Fatalf("open %q: %v", want, err)
	}
	if got != want {
		t.Fatalf("opened %q, want %q", got, want)
	}
}

func tryMac(ctx context.Context, b *seal.Block, scope string) ([]byte, error) {
	res, err := b.Mac(ctx, connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: "lookup", Scope: scope, Label: "l", Input: []byte("i")}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetMac(), nil
}

func macValue(t *testing.T, b *seal.Block, scope string) []byte {
	t.Helper()
	mac, err := tryMac(t.Context(), b, scope)
	if err != nil {
		t.Fatal(err)
	}
	return mac
}

func generationOf(envelope []byte) uint32 { return binary.BigEndian.Uint32(envelope[2:6]) }

// Transit has no key agreement, so wrapped data keys, of either form, are refused at the start.
func TestSealOverOpenBaoRefusesWrappedDataKeys(t *testing.T) {
	s := newBaoServer(t)
	o := s.options(seal.KeyPurposes("", openBaoPurposes))
	o.TokenFile = filepath.Join(t.TempDir(), "token")
	_, err := openbao.New(o)
	if err == nil || !strings.Contains(err.Error(), "Transit has no key agreement") {
		t.Fatalf("the driver with the declaration of wrapped data keys: %v", err)
	}
	t.Log(err)

	// A driver that started with the declaration of data keys under the root, and a block that asks for wraps.
	decls := seal.KeyPurposesUnderRoot("", "", openBaoPurposes)
	s.makeKeys(t, decls)
	keys, store := s.served(t, decls), memoryItems(t)
	for name, form := range map[string]seal.WrapForm{"proven": seal.WrapsProven, "first form": seal.WrapsFirstForm} {
		_, err := seal.New(t.Context(), seal.Options{
			Keys: keys, Items: store, Purposes: openBaoPurposes, Rules: seal.AllowAll(), Installation: "app", Wraps: form,
		})
		if err == nil || !strings.Contains(err.Error(), "as ECDH-P384 with agree") {
			t.Errorf("%s: %v", name, err)
		}
		t.Log(name+":", err)
	}
}

// The whole kit of the seal block, with data keys under the root, twice against one store.
func TestSealOverOpenBaoPassesTheKit(t *testing.T) {
	s := newBaoServer(t)
	decls := seal.KeyPurposesUnderRoot("", "", sealconformance.Purposes())
	s.makeKeys(t, decls)
	b, err := seal.New(t.Context(), seal.Options{
		Keys: s.served(t, decls), Items: memoryItems(t), Purposes: sealconformance.Purposes(), Rules: sealconformance.Rules(),
		Installation: "kit", DataKeys: seal.DataKeysUnderRoot,
		SealsPerGeneration: sealconformance.SealsPerGeneration, SealReservation: sealconformance.SealReservation,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	hc, stop := socket.InProcess(b.Handler())
	t.Cleanup(stop)
	client := sealv1alpha1connect.NewSealServiceClient(hc, "http://seal", call.ClientOptions()...)
	for range 2 {
		var out bytes.Buffer
		if err := sealconformance.Run(t.Context(), client, &out); err != nil {
			t.Fatalf("%v\n%s", err, &out)
		}
		t.Log(out.String())
	}
}

// A restart, a rotation of the block and of the root's key, a mark, keyed hashes and an erasure.
func TestSealOverOpenBaoThroughItsLife(t *testing.T) {
	s := newBaoServer(t)
	decls := seal.KeyPurposesUnderRoot("", "", openBaoPurposes)
	s.makeKeys(t, decls)
	store := memoryItems(t)
	start := func() *seal.Block { return startUnderRoot(t, s.served(t, decls), store, openBaoPurposes) }
	ctx := t.Context()

	a := start()
	first, mac := sealValue(t, a, "t1", "one"), macValue(t, a, "t1")
	other := sealValue(t, a, "t2", "other")
	stored := items(t, store, "seal/rootkey/")

	// A restart: a new driver and a new block, with nothing in memory. No key is made again.
	a.Close()
	s.count()
	a = start()
	openValue(t, a, "t1", first, "one")
	if !bytes.Equal(macValue(t, a, "t1"), mac) {
		t.Fatal("another hash after a restart")
	}
	if g := generationOf(sealValue(t, a, "t1", "again")); g != 1 {
		t.Fatalf("after a restart the block seals under generation %d", g)
	}
	if n := s.count()["POST datakey"]; n != 0 {
		t.Fatalf("%d data keys made after a restart", n)
	}
	if got := items(t, store, "seal/rootkey/"); !slices.Equal(got, stored) {
		t.Fatalf("the stored keys changed: %v, was %v", got, stored)
	}

	// A rotation of the block.
	rot, err := a.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "sessions", Scope: "t1"}))
	if err != nil {
		t.Fatal(err)
	}
	second := sealValue(t, a, "t1", "two")
	if rot.Msg.GetGeneration() != 2 || !rot.Msg.GetFinished() || generationOf(second) != 2 {
		t.Fatalf("rotation: %v, sealed under %d", rot.Msg, generationOf(second))
	}
	openValue(t, a, "t1", first, "one")

	// A rotation of the root's Transit key: old blobs keep opening, new ones are under the new version.
	s.admin(t, http.MethodPost, s.mount+"/keys/atoom-data-root/rotate", nil)
	a = start()
	openValue(t, a, "t1", first, "one")
	openValue(t, a, "t1", second, "two")
	if _, err := a.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "sessions", Scope: "t1"})); err != nil {
		t.Fatal(err)
	}
	third := sealValue(t, a, "t1", "three")

	// A mark: the marked generation seals no more and still opens, on this instance at once and on another at Forget.
	b := start()
	if g := generationOf(sealValue(t, b, "t1", "b")); g != 3 {
		t.Fatalf("the second instance seals under %d", g)
	}
	marked, err := a.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: "sessions", Scope: "t1", Generation: 3}))
	if err != nil {
		t.Fatal(err)
	}
	if g := generationOf(sealValue(t, a, "t1", "four")); marked.Msg.GetGeneration() != 4 || g != 4 {
		t.Fatalf("after the mark: %v, sealed under %d", marked.Msg, g)
	}
	b.Forget()
	if g := generationOf(sealValue(t, b, "t1", "b2")); g != 4 {
		t.Fatalf("the other instance seals under %d after the mark", g)
	}
	openValue(t, b, "t1", third, "three")

	// Keyed hashes: the same on every instance, apart for another scope, new after a rotation of the hash key.
	if !bytes.Equal(macValue(t, b, "t1"), mac) || bytes.Equal(macValue(t, b, "t2"), mac) || len(mac) != 48 {
		t.Fatal("keyed hashes")
	}
	if _, err := b.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "lookup", Scope: "t1"})); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(macValue(t, b, "t1"), mac) {
		t.Fatal("the same hash after a rotation")
	}

	// An erasure of one scope leaves the other.
	if _, err := a.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t1"})); err != nil {
		t.Fatal(err)
	}
	b.Forget()
	for _, block := range []*seal.Block{a, b, start()} {
		_, err := tryOpen(ctx, block, "t1", first)
		refusedAs(t, "an erased scope", err, connect.CodePermissionDenied, "open")
		openValue(t, block, "t2", other, "other")
	}
	if got := items(t, store, "seal/rootkey/t1/"); len(got) != 0 {
		t.Fatalf("keys left: %v", got)
	}
}

// OpenBao is away for a while: what needs it fails with a reason, what is in memory works, and afterwards everything is as before.
func TestSealOverOpenBaoWhileItIsAway(t *testing.T) {
	purposes := append(slices.Clone(openBaoPurposes), seal.Purpose{Name: "tokens", Use: seal.UseSign, Algorithm: purpose.ES256})
	for name, state := range map[string]int32{"the connection is closed": baoDown, "no answer": baoHangs} {
		t.Run(name, func(t *testing.T) {
			s := newBaoServer(t)
			decls := seal.KeyPurposesUnderRoot("", "", purposes)
			s.makeKeys(t, decls)
			store := memoryItems(t)
			driver := func() keyv1alpha1connect.KeyStoreServiceClient {
				o := s.options(decls)
				o.Timeout = 500 * time.Millisecond
				o.TokenFile = filepath.Join(t.TempDir(), "token")
				s.tokenFile(t, o.TokenFile, decls, "1h")
				return s.driver(t, o)
			}
			ctx := t.Context()
			a := startUnderRoot(t, driver(), store, purposes)
			first, mac := sealValue(t, a, "t1", "one"), macValue(t, a, "t1")
			// An instance that runs and holds no data key yet.
			b := startUnderRoot(t, driver(), store, purposes)
			stored := items(t, store, "seal/")
			sign := func(block *seal.Block) error {
				_, err := block.Sign(ctx, connect.NewRequest(&sealv1alpha1.SignRequest{Purpose: "tokens", Content: []byte("c")}))
				return err
			}

			s.state.Store(state)
			// What is in memory works.
			openValue(t, a, "t1", first, "one")
			sealValue(t, a, "t1", "held")
			if !bytes.Equal(macValue(t, a, "t1"), mac) {
				t.Fatal("another hash")
			}
			// What needs OpenBao says why it fails.
			_, err := tryOpen(ctx, b, "t1", first)
			refusedAs(t, "open with no key in memory", err, connect.CodeUnavailable, "root")
			t.Log(err)
			_, err = trySeal(ctx, b, "t1", "x")
			refusedAs(t, "seal with no key in memory", err, connect.CodeUnavailable, "root")
			_, err = tryMac(ctx, b, "t1")
			refusedAs(t, "hash with no key in memory", err, connect.CodeUnavailable, "root")
			_, err = trySeal(ctx, a, "t9", "x")
			refusedAs(t, "a new scope", err, connect.CodeUnavailable, "root")
			_, err = a.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "sessions", Scope: "t1"}))
			refusedAs(t, "rotate", err, connect.CodeUnavailable, "root")
			refusedAs(t, "sign", sign(a), connect.CodeUnavailable, "key")
			// A host with no signing purpose starts while OpenBao is away; with one, it does not, because the start reads the key.
			late := startUnderRoot(t, driver(), store, openBaoPurposes)
			_, err = tryOpen(ctx, late, "t1", first)
			refusedAs(t, "a block started while away", err, connect.CodeUnavailable, "root")
			if _, err := seal.New(ctx, seal.Options{
				Keys: driver(), Items: store, Purposes: purposes, Rules: seal.AllowAll(), Installation: "app", DataKeys: seal.DataKeysUnderRoot,
			}); err == nil {
				t.Error("a block with a signing purpose started while OpenBao was away")
			} else {
				t.Log("start:", err)
			}
			if got := items(t, store, "seal/"); !slices.Equal(got, stored) {
				t.Fatalf("items written while away: %v, was %v", got, stored)
			}

			// Back: the same instances work, with no Forget and no restart.
			s.state.Store(baoThere)
			s.count()
			openValue(t, b, "t1", first, "one")
			openValue(t, late, "t1", first, "one")
			if !bytes.Equal(macValue(t, b, "t1"), mac) {
				t.Fatal("another hash after the outage")
			}
			if g := generationOf(sealValue(t, b, "t1", "back")); g != 1 {
				t.Fatalf("sealed under generation %d after the outage", g)
			}
			if err := sign(a); err != nil {
				t.Fatal(err)
			}
			if n := s.count()["POST datakey"]; n != 0 {
				t.Fatalf("%d data keys made after the outage", n)
			}
		})
	}
}

// A token ends in the middle: the calls that need OpenBao are refused as denied, and work again when a new token is in the file. No
// restart of the driver or of the block.
func TestSealOverOpenBaoWithATokenThatEnds(t *testing.T) {
	s := newBaoServer(t)
	decls := seal.KeyPurposesUnderRoot("", "", openBaoPurposes)
	s.makeKeys(t, decls)
	store := memoryItems(t)
	o := s.options(decls)
	o.TokenFile = filepath.Join(t.TempDir(), "token")
	s.tokenFile(t, o.TokenFile, decls, "3s")
	a := startUnderRoot(t, s.driver(t, o), store, openBaoPurposes)
	first, mac := sealValue(t, a, "t1", "one"), macValue(t, a, "t1")
	stored := items(t, store, "seal/rootkey/")

	time.Sleep(5 * time.Second)
	ctx := t.Context()
	openValue(t, a, "t1", first, "one") // the key is in memory
	a.Forget()
	_, err := tryOpen(ctx, a, "t1", first)
	refusedAs(t, "open with an ended token", err, connect.CodeUnavailable, "denied")
	t.Log(err)
	_, err = trySeal(ctx, a, "t1", "x")
	refusedAs(t, "seal with an ended token", err, connect.CodeUnavailable, "denied")
	_, err = tryMac(ctx, a, "t1")
	refusedAs(t, "hash with an ended token", err, connect.CodeUnavailable, "denied")
	_, err = trySeal(ctx, a, "t9", "x")
	refusedAs(t, "a new scope with an ended token", err, connect.CodeUnavailable, "denied")
	if got := items(t, store, "seal/rootkey/"); !slices.Equal(got, stored) {
		t.Fatalf("keys written with an ended token: %v, was %v", got, stored)
	}

	s.tokenFile(t, o.TokenFile, decls, "1h")
	openValue(t, a, "t1", first, "one")
	if !bytes.Equal(macValue(t, a, "t1"), mac) {
		t.Fatal("another hash with the new token")
	}
	if g := generationOf(sealValue(t, a, "t1", "back")); g != 1 {
		t.Fatalf("sealed under generation %d with the new token", g)
	}
}

// With a JWT login the driver takes a new token itself: before the old one ends, and after one is revoked (one call is refused).
func TestSealOverOpenBaoWithALogin(t *testing.T) {
	s := newBaoServer(t)
	decls := seal.KeyPurposesUnderRoot("", "", openBaoPurposes)
	s.makeKeys(t, decls)
	issuer, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&issuer.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	auth := "jwt-" + s.mount
	s.admin(t, http.MethodPost, "sys/auth/"+auth, map[string]any{"type": "jwt"})
	s.admin(t, http.MethodPost, "auth/"+auth+"/config", map[string]any{
		"jwt_validation_pubkeys": []string{string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))},
	})
	s.admin(t, http.MethodPost, "auth/"+auth+"/role/atoom", map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{"atoom"},
		"token_policies": []string{s.policy(t, decls)}, "token_no_default_policy": true, "token_ttl": "3s", "token_max_ttl": "3s",
	})
	part := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signed := part(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." +
		part(map[string]any{"sub": "a-workload", "aud": "atoom", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, issuer, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	o := s.options(decls)
	o.AuthMount, o.Role, o.JWTFile = auth, "atoom", filepath.Join(t.TempDir(), "jwt")
	if err := os.WriteFile(o.JWTFile, []byte(signed+"."+base64.RawURLEncoding.EncodeToString(sig)), 0o600); err != nil {
		t.Fatal(err)
	}
	a := startUnderRoot(t, s.driver(t, o), memoryItems(t), openBaoPurposes)
	s.count()
	for i := range 8 {
		sealValue(t, a, fmt.Sprintf("s%d", i), "v")
		time.Sleep(time.Second)
	}
	calls := s.count()
	if calls["POST auth/"+auth+"/login"] < 2 {
		t.Fatalf("no new login: %v", calls)
	}
	t.Log("8 new scopes over 8 s with tokens of 3 s:", calls)

	// A revocation: with a token that lives long, so that the driver still holds the revoked one at the next call.
	s.admin(t, http.MethodPost, "auth/"+auth+"/role/long", map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{"atoom"},
		"token_policies": []string{s.policy(t, decls)}, "token_no_default_policy": true, "token_ttl": "1h",
	})
	o.Role = "long"
	b := startUnderRoot(t, s.driver(t, o), memoryItems(t), openBaoPurposes)
	sealValue(t, b, "before", "v")
	s.admin(t, http.MethodPost, "sys/leases/revoke-prefix/auth/"+auth+"/login?sync=true", nil)
	_, err = trySeal(t.Context(), b, "after", "v")
	refusedAs(t, "the first call after a revocation", err, connect.CodeUnavailable, "denied")
	sealValue(t, b, "after", "v")
}

// What 1000 seals cost OpenBao with the default cache.
func TestSealOverOpenBaoCalls(t *testing.T) {
	s := newBaoServer(t)
	decls := seal.KeyPurposesUnderRoot("", "", openBaoPurposes)
	s.makeKeys(t, decls)
	store := memoryItems(t)
	a := startUnderRoot(t, s.served(t, decls), store, openBaoPurposes)
	check := func(what string, want map[string]int) {
		t.Helper()
		got := s.count()
		t.Log(what+":", got)
		if !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	check("the start", map[string]int{})
	var envelope []byte
	for range 1000 {
		envelope = sealValue(t, a, "t1", "v")
	}
	check("1000 seals in one scope", map[string]int{"GET keys": 1, "POST datakey": 1, "POST decrypt": 1})
	for i := range 1000 {
		sealValue(t, a, fmt.Sprintf("u%d", i%10), "v")
	}
	check("1000 seals over 10 new scopes", map[string]int{"POST datakey": 10, "POST decrypt": 10})
	b := startUnderRoot(t, s.served(t, decls), store, openBaoPurposes)
	for range 1000 {
		openValue(t, b, "t1", envelope, "v")
	}
	check("1000 opens on another instance", map[string]int{"GET keys": 1, "POST decrypt": 1})
}

// Signing with a wrapped pair, which the kit does not reach: a minter seals a pair under the root, the block signs with it. The pairs and
// the data keys lie under two Transit keys, and in the second case under one.
func TestSealOverOpenBaoSignsWithAWrappedPair(t *testing.T) {
	purposes := append(slices.Clone(openBaoPurposes),
		seal.Purpose{Name: "ring", Use: seal.UseSignWrapped, Algorithm: purpose.ES256, Class: seal.ClassWorking})
	for name, shared := range map[string]bool{"two Transit keys": false, "one Transit key": true} {
		t.Run(name, func(t *testing.T) {
			s := newBaoServer(t)
			server := seal.KeyPurposesUnderRoot("", "", purposes)
			minter := []purpose.Declaration{{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt}}}
			var names map[string]string
			made := server
			if shared {
				names = map[string]string{"data-root": "atoom-root"}
				made = minter
			}
			s.makeKeys(t, made)
			// The policy names a key by its purpose, so with one key the server's rights are written for "root".
			driver := func(decls, rights []purpose.Declaration, names map[string]string) keyv1alpha1connect.KeyStoreServiceClient {
				o := s.options(decls)
				o.KeyNames = names
				o.TokenFile = filepath.Join(t.TempDir(), "token")
				s.tokenFile(t, o.TokenFile, rights, "1h")
				return s.driver(t, o)
			}
			rights := server
			if shared {
				rights = []purpose.Declaration{{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.DataKey, purpose.Decrypt}}}
			}
			serverNames := maps.Clone(names)
			store := memoryItems(t)
			b := startUnderRoot(t, driver(server, rights, serverNames), store, purposes)
			mint := driver(minter, minter, nil)
			ctx := t.Context()
			generation := uint64(time.Now().UnixMilli()) / uint64((24 * time.Hour).Milliseconds()) //nolint:gosec // both are positive
			pair, err := mint.GenerateDataKeyPairWithoutPlaintext(ctx, connect.NewRequest(&keyv1alpha1.GenerateDataKeyPairWithoutPlaintextRequest{
				Purpose: "root", Spec: "P-256",
				Context: &keyv1alpha1.EncryptionContext{Domain: "token", Installation: "app", Scope: "t1", Purpose: "ring", Generation: generation},
			}))
			if err != nil {
				t.Fatal(err)
			}
			pub, err := x509.ParsePKIXPublicKey(pair.Msg.GetSpkiDer())
			if err != nil {
				t.Fatal(err)
			}
			ec := pub.(*ecdsa.PublicKey)
			point, err := ec.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			enc := base64.RawURLEncoding.EncodeToString
			thumb := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + enc(point[1:33]) + `","y":"` + enc(point[33:]) + `"}`))
			kid := enc(thumb[:])
			sign := func(block *seal.Block, scope string) (*connect.Response[sealv1alpha1.SignWrappedResponse], error) {
				return block.SignWrapped(ctx, connect.NewRequest(&sealv1alpha1.SignWrappedRequest{
					Purpose: "ring", Scope: scope, Domain: "token", Installation: "app", Generation: generation,
					Blob: pair.Msg.GetPrivateBlob(), Kid: kid, Algorithm: purpose.ES256, Content: []byte("content"),
				}))
			}
			if _, err := b.CheckWrapped(ctx, connect.NewRequest(&sealv1alpha1.CheckWrappedRequest{
				Purpose: "ring", Scope: "t1", Domain: "token", Installation: "app", Generation: generation,
				Blob: pair.Msg.GetPrivateBlob(), Kid: kid, Algorithm: purpose.ES256,
			})); err != nil {
				t.Fatal(err)
			}
			res, err := sign(b, "t1")
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte("content"))
			if !ecdsa.VerifyASN1(ec, digest[:], res.Msg.GetSignatureDer()) {
				t.Fatal("the signature does not verify")
			}
			_, err = sign(b, "t2")
			refusedAs(t, "another scope", err, connect.CodeInvalidArgument, "blob")
			// A restart of the block: the blob still opens.
			if _, err := sign(startUnderRoot(t, driver(server, rights, serverNames), store, purposes), "t1"); err != nil {
				t.Fatal(err)
			}
			if _, err := b.RevokeWrapped(ctx, connect.NewRequest(&sealv1alpha1.RevokeWrappedRequest{Purpose: "ring", Scope: "t1", Generation: generation, Kid: kid})); err != nil {
				t.Fatal(err)
			}
			_, err = sign(b, "t1")
			refusedAs(t, "a revoked pair", err, connect.CodeFailedPrecondition, "revoked")
			// The data keys of the same block, beside the pairs.
			openValue(t, b, "t1", sealValue(t, b, "t1", "v"), "v")
		})
	}
}
