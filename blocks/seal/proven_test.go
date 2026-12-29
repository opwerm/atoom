package seal_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/envelope"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// values is the store's items with their values, to see that nothing was written over.
func values(items *fakeItems) string {
	var out strings.Builder
	for _, k := range items.keysWith("") {
		items.mu.Lock()
		fmt.Fprintf(&out, "%s %x\n", k, items.items[k].GetValue())
		items.mu.Unlock()
	}
	return out.String()
}

func (e *env) rotate(scope string) (uint32, error) {
	res, err := e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: scope}))
	if err != nil {
		return 0, err
	}
	return res.Msg.GetGeneration(), nil
}

func (e *env) mac(p, scope string, g uint32) ([]byte, error) {
	res, err := e.client.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: p, Scope: scope, Label: "l", Input: []byte("in"), Generation: g}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetMac(), nil
}

func (e *env) rewrap(t *testing.T) uint32 {
	t.Helper()
	res, err := e.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetWritten()
}

func generation(t *testing.T, envl []byte) uint32 {
	t.Helper()
	h, err := envelope.ParseHeader(envl)
	if err != nil {
		t.Fatal(err)
	}
	return h.Generation
}

// A node that left the list still made wraps that others hold. Named a former maker it is trusted for them, and a pass writes them again
// as the node's own, after which the name can go.
func TestAFormerMakersWrapsAreWrittenAgain(t *testing.T) {
	var list []*ecdh.PublicKey
	recipients := func(context.Context) ([]*ecdh.PublicKey, error) { return list, nil }
	a := start(t, setup{wraps: seal.WrapsProven, recipients: recipients})
	b := start(t, setup{wraps: seal.WrapsProven, recipients: recipients, items: a.items})
	list = []*ecdh.PublicKey{a.block.WrappingKey(), b.block.WrappingKey()}
	envl := a.seal(t, "t1", "made by A")
	list = []*ecdh.PublicKey{b.block.WrappingKey()}
	restart := func(former ...*ecdh.PublicKey) *env {
		return start(t, setup{wraps: seal.WrapsProven, recipients: recipients, items: a.items, keys: b.keys, formerMakers: former})
	}
	if _, err := restart().open("t1", envl); reasonOf(err) != seal.ReasonWrap {
		t.Fatalf("B trusted a node that is not listed: %v", err)
	}
	with := restart(a.block.WrappingKey())
	if got, err := with.open("t1", envl); err != nil || got != "made by A" {
		t.Fatalf("with the former maker: %q, %v", got, err)
	}
	with.rewrap(t)
	if got, err := restart().open("t1", envl); err != nil || got != "made by A" {
		t.Fatalf("after the pass, without the former maker: %q, %v", got, err)
	}
}

// No seal and no hash is made under a generation below the purpose's floor; what an older one sealed still opens.
func TestMinGeneration(t *testing.T) {
	old := start(t, setup{})
	envl := old.seal(t, "t1", "old")
	oldMac, err := old.mac(conformance.PurposeMac, "t1", 0)
	if err != nil {
		t.Fatal(err)
	}
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == conformance.PurposeSeal || purposes[i].Name == conformance.PurposeMac {
			purposes[i].MinGeneration = 3
		}
	}
	e := start(t, setup{keys: old.keys, items: old.items, purposes: purposes})
	if g := generation(t, e.seal(t, "t1", "new")); g != 3 {
		t.Fatalf("sealed under generation %d, want 3", g)
	}
	if g := generation(t, e.seal(t, "new-scope", "new")); g != 3 {
		t.Fatalf("the first key of a scope is generation %d, want 3", g)
	}
	if m, err := e.mac(conformance.PurposeMac, "t1", 0); err != nil || bytes.Equal(m, oldMac) {
		t.Fatalf("a hash under the old generation: %v", err)
	}
	if got, err := e.open("t1", envl); err != nil || got != "old" {
		t.Fatalf("an older value: %q, %v", got, err)
	}
	if g, err := e.rotate("t1"); err != nil || g != 4 {
		t.Fatalf("rotate: %d, %v", g, err)
	}
}

// The highest generation is the last one: a rotation from it is refused and does not run over to 0.
func TestTheHighestGenerationIsNotRunOver(t *testing.T) {
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == conformance.PurposeSeal {
			purposes[i].MinGeneration = math.MaxUint32
		}
	}
	e := start(t, setup{purposes: purposes})
	envl := e.seal(t, "t1", "last")
	if g := generation(t, envl); g != math.MaxUint32 {
		t.Fatalf("sealed under generation %d", g)
	}
	snap := snapshot(e.items)
	g, err := e.rotate("t1")
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != seal.ReasonGeneration {
		t.Fatalf("a rotation from the highest generation answered %d, %v", g, err)
	}
	if snapshot(e.items) != snap {
		t.Fatal("the refused rotation wrote")
	}
}

// While the two forms are both there, a proven block opens what the first form sealed, until the time the host set, and seals and hashes
// with proven wraps alone. A first-form block opens what was sealed under proven wraps, so the host can roll back.
func TestTheMoveFromTheFirstForm(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	old := start(t, setup{wraps: seal.WrapsFirstForm, now: clock})
	first := old.seal(t, "t1", "first form")
	oldMac, err := old.mac(conformance.PurposeMac, "t1", 0)
	if err != nil {
		t.Fatal(err)
	}
	e := start(t, setup{wraps: seal.WrapsProven, firstUntil: now.Add(time.Hour), now: clock, keys: old.keys, items: old.items})
	proven := e.seal(t, "t1", "proven")
	// One header can name two keys, one of each form.
	if generation(t, first) != 1 || generation(t, proven) != 1 {
		t.Fatalf("generations %d and %d", generation(t, first), generation(t, proven))
	}
	for envl, want := range map[string]string{string(first): "first form", string(proven): "proven"} {
		for _, block := range []*env{e, old} {
			if got, err := block.open("t1", []byte(envl)); err != nil || got != want {
				t.Fatalf("%q, %v, want %q", got, err, want)
			}
		}
	}
	if m, err := e.mac(conformance.PurposeMac, "t1", 0); err != nil || bytes.Equal(m, oldMac) {
		t.Fatalf("a proven block hashed under a first-form key: %v", err)
	}
	mu.Lock()
	now = now.Add(time.Hour + time.Second)
	mu.Unlock()
	e.block.Forget()
	if got, err := e.open("t1", first); err == nil {
		t.Fatalf("a first-form value opened after the time: %q", got)
	}
	if got, err := e.open("t1", proven); err != nil || got != "proven" {
		t.Fatalf("%q, %v", got, err)
	}
	never := start(t, setup{wraps: seal.WrapsProven, keys: old.keys, items: old.items})
	if got, err := never.open("t1", first); err == nil {
		t.Fatalf("a first-form value opened with no time set: %q", got)
	}
}

// Erase removes the keys of both forms.
func TestEraseRemovesBothForms(t *testing.T) {
	old := start(t, setup{wraps: seal.WrapsFirstForm})
	old.seal(t, "gone", "v")
	e := start(t, setup{wraps: seal.WrapsProven, keys: old.keys, items: old.items})
	e.seal(t, "gone", "v")
	if _, err := e.client.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "gone"})); err != nil {
		t.Fatal(err)
	}
	for _, k := range e.items.keysWith("seal/") {
		if strings.Contains(k, "/gone/") {
			t.Errorf("left: %s", k)
		}
	}
}

// What the move and the recipients cost at the key port: a first-form wrap is made with no call and opened with one; a proven wrap is
// made with one for each recipient and opened with two.
func TestEcdhCalls(t *testing.T) {
	for _, c := range []struct {
		name                 string
		wraps                seal.WrapForm
		recipients           int
		makeCalls, openCalls int64
	}{
		{"first form, one recipient", seal.WrapsFirstForm, 1, 0, 1},
		{"first form, three recipients", seal.WrapsFirstForm, 3, 0, 1},
		{"proven, one recipient", seal.WrapsProven, 1, 1, 2},
		{"proven, three recipients", seal.WrapsProven, 3, 3, 2},
	} {
		var list []*ecdh.PublicKey
		recipients := func(context.Context) ([]*ecdh.PublicKey, error) { return list, nil }
		e := start(t, setup{wraps: c.wraps, recipients: recipients})
		list = []*ecdh.PublicKey{e.block.WrappingKey()}
		for range c.recipients - 1 {
			k, err := ecdh.P384().GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			list = append(list, k.PublicKey())
		}
		before := e.keys.ecdhN.Load()
		envl := e.seal(t, "t1", "v")
		made := e.keys.ecdhN.Load() - before
		e.block.Forget()
		before = e.keys.ecdhN.Load()
		if _, err := e.open("t1", envl); err != nil {
			t.Fatal(err)
		}
		opened := e.keys.ecdhN.Load() - before
		t.Logf("%s: %d Ecdh to make a key and seal, %d to open", c.name, made, opened)
		// The seal that made the key may also have opened it from the store; the cache holds it from the make.
		if made != c.makeCalls || opened != c.openCalls {
			t.Errorf("%s: made %d, opened %d, want %d and %d", c.name, made, opened, c.makeCalls, c.openCalls)
		}
	}
}

func TestNewRefusesWrapOptionsThatAreNotRight(t *testing.T) {
	e := start(t, setup{})
	good := seal.Options{Purposes: conformance.Purposes(), Rules: seal.AllowAll(), Installation: "i", Wraps: seal.WrapsProven}
	khc, kstop := socket.InProcess(keyv1alpha1connect.NewKeyStoreServiceHandler(e.keys))
	defer kstop()
	good.Keys = keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key")
	ihc, istop := socket.InProcess(storev1alpha1connect.NewItemServiceHandler(e.items))
	defer istop()
	good.Items = storev1alpha1connect.NewItemServiceClient(ihc, "http://store")
	p256, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		change func(*seal.Options)
		says   string
	}{
		"no wraps":                        {func(o *seal.Options) { o.Wraps = 0 }, "there is no default"},
		"an unknown form":                 {func(o *seal.Options) { o.Wraps = 3 }, "Wraps"},
		"an end in the first form":        {func(o *seal.Options) { o.Wraps, o.OpenFirstFormUntil = seal.WrapsFirstForm, time.Now() }, "OpenFirstFormUntil"},
		"a former maker of another curve": {func(o *seal.Options) { o.FormerMakers = []*ecdh.PublicKey{p256.PublicKey()} }, "FormerMakers"},
		"a floor where the caller names the generation": {func(o *seal.Options) {
			o.Purposes = []seal.Purpose{{Name: "m", Use: seal.UseMac, CallerGeneration: true, MinGeneration: 2}}
		}, "MinGeneration"},
	} {
		o := good
		c.change(&o)
		if _, err := seal.New(context.Background(), o); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
