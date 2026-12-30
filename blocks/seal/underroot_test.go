package seal_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/key/purpose"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// The data keys under the root (record 0099).

func noRecipients(context.Context) ([]*ecdh.PublicKey, error) { return nil, nil }

func rootItem(scope, p string, generation int) string {
	return fmt.Sprintf("seal/rootkey/%s/%s/%d", scope, p, generation)
}

func startU(t *testing.T, s setup) *env {
	t.Helper()
	s.underRoot = true
	return start(t, s)
}

// sealAt seals "v" in a scope under a purpose and returns the envelope and the generation in its header.
func (e *env) sealAt(p, scope string) ([]byte, uint32, error) {
	res, err := e.client.Seal(context.Background(), connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: p, Scope: scope, Address: []string{"a"}, Plaintext: []byte("v")}))
	if err != nil {
		return nil, 0, err
	}
	env := res.Msg.GetEnvelope()
	return env, uint32(env[2])<<24 | uint32(env[3])<<16 | uint32(env[4])<<8 | uint32(env[5]), nil
}

func (e *env) openAt(p, scope string, envl []byte) error {
	_, err := e.client.Open(context.Background(), connect.NewRequest(&sealv1alpha1.OpenRequest{Items: []*sealv1alpha1.OpenItem{
		{Purpose: p, Scope: scope, Address: []string{"a"}, Envelope: envl},
	}}))
	return err
}

// macOf is a keyed hash under the data key of the mac purpose in a scope, and what the answer says of proven_wraps.
func (e *env) macOf(t *testing.T, scope string) ([]byte, bool) {
	t.Helper()
	res, err := e.client.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: conformance.PurposeMac, Scope: scope, Label: "l", Input: []byte("i")}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetMac(), res.Msg.GetProvenWraps()
}

// put writes an item as somebody who can write the store would.
func (f *fakeItems) put(key string, value []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := uint64(1)
	if old, ok := f.items[key]; ok {
		v = old.GetVersion() + 1
	}
	f.items[key] = &storev1alpha1.DriverItem{Key: []byte(key), Version: v, Value: bytes.Clone(value)}
}

func (f *fakeItems) value(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.items[key].GetValue()
}

func TestUnderRootTheBlockPassesItsKit(t *testing.T) {
	e := startU(t, setup{})
	var out bytes.Buffer
	if err := conformance.Run(context.Background(), e.client, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if n := e.keys.ecdhN.Load(); n != 0 {
		t.Fatalf("%d key agreements under the root", n)
	}
	if n := e.keys.root.encryptN.Load(); n != 0 {
		t.Fatalf("%d Encrypt or key pair calls of the server's block", n)
	}
}

// One blob for each scope, purpose and generation, under a context of the domain seal; no wrapping key and no key agreement.
func TestUnderRootOneBlobForEachKey(t *testing.T) {
	e := startU(t, setup{})
	envl := e.seal(t, "", "own")
	if got, want := e.items.keysWith("seal/"), []string{rootItem("-", conformance.PurposeSeal, 1), "seal/rootcount/-/" + conformance.PurposeSeal + "/1"}; !slices.Equal(got, []string{want[1], want[0]}) && !slices.Equal(got, want) {
		t.Fatalf("the store holds %q, want %q", got, want)
	}
	e.block.Forget()
	if got, err := e.open("", envl); err != nil || got != "own" {
		t.Fatalf("open after Forget: %q, %v", got, err)
	}
	cs := e.keys.decryptContexts()
	if len(cs) != 2 {
		t.Fatalf("%d Decrypt calls, want one of the make and one of the open", len(cs))
	}
	for _, c := range cs {
		if c.GetDomain() != "seal" || c.GetInstallation() != "test" || c.GetScope() != "-" || c.GetPurpose() != conformance.PurposeSeal || c.GetGeneration() != 1 {
			t.Fatalf("the context is %v", c)
		}
	}
	if e.block.Recipient() != "" || e.block.WrappingKey() != nil || e.keys.ecdhN.Load() != 0 {
		t.Fatal("a block under the root has a wrapping key, or agreed on a key")
	}
	for _, d := range seal.KeyPurposesUnderRoot("", "", conformance.Purposes()) {
		if d.Algorithm == purpose.ECDHP384 {
			t.Fatalf("the declaration holds the wrapping purpose %q", d.Name)
		}
	}
	caps, err := e.client.Capabilities(context.Background(), connect.NewRequest(&sealv1alpha1.CapabilitiesRequest{}))
	if err != nil || !caps.Msg.GetProvenWraps() || caps.Msg.GetRecipient() != "" {
		t.Fatalf("capabilities: %v, %v", caps.Msg, err)
	}
}

// Instances that make the first key at once: one blob is created, and every instance seals under the winner's.
func TestUnderRootTheLosersOfACreateUseTheWinners(t *testing.T) {
	const n = 3
	first := startU(t, setup{})
	all := []*env{first}
	for range n - 1 {
		all = append(all, startU(t, setup{items: first.items, keys: first.keys}))
	}
	// Every instance has its key from the root before any of them writes it.
	var arrived atomic.Int64
	together := make(chan struct{})
	hook := func(r *storev1alpha1.TransactRequest) {
		if len(r.GetPuts()) == 1 && strings.HasPrefix(string(r.GetPuts()[0].GetKey()), "seal/rootkey/") {
			if arrived.Add(1) == n {
				close(together)
			}
			select {
			case <-together:
			case <-time.After(5 * time.Second):
			}
		}
	}
	first.items.beforeTransact.Store(&hook)
	envs := make([][]byte, n)
	var wg sync.WaitGroup
	for i, e := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			env, _, err := e.sealAt(conformance.PurposeSeal, "race")
			if err != nil {
				t.Error(err)
			}
			envs[i] = env
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	if got := first.items.keysWith("seal/rootkey/"); len(got) != 1 {
		t.Fatalf("the store holds %q, want one blob", got)
	}
	if first.keys.root.generateN.Load() != n {
		t.Fatalf("%d instances asked the root for a key, want %d (the race did not happen)", first.keys.root.generateN.Load(), n)
	}
	for i, e := range all {
		for j, env := range envs {
			if err := e.openAt(conformance.PurposeSeal, "race", env); err != nil {
				t.Fatalf("instance %d does not open what %d sealed: %v", i, j, err)
			}
		}
	}
}

func TestUnderRootGenerations(t *testing.T) {
	floored := conformance.Purposes()
	floored[0].MinGeneration = 5
	items := newFakeItems()
	first := startU(t, setup{items: items})
	old, g, err := first.sealAt(conformance.PurposeSeal, "s")
	if err != nil || g != 1 {
		t.Fatalf("the first key is generation %d, %v", g, err)
	}
	e := startU(t, setup{items: items, keys: first.keys, purposes: floored})
	for _, scope := range []string{"s", "fresh"} {
		_, _, err = e.sealAt(conformance.PurposeSeal, scope)
		wantRefusal(t, "below MinGeneration "+scope, err, connect.CodeUnavailable, seal.ReasonRotate, "")
		res, err := e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: scope}))
		if err != nil || res.Msg.GetGeneration() != 6 || !res.Msg.GetFinished() {
			t.Fatalf("rotate %s: %v, %v", scope, res, err)
		}
		if _, g, err = e.sealAt(conformance.PurposeSeal, scope); err != nil || g != 6 {
			t.Fatalf("%s: sealed under %d, %v", scope, g, err)
		}
	}
	if err := e.openAt(conformance.PurposeSeal, "s", old); err != nil {
		t.Fatalf("an older generation does not open: %v", err)
	}
	// The seal limit rotates.
	limited := startU(t, setup{limit: 2, reserve: 1})
	var seen []uint32
	for range 5 {
		_, g, err := limited.sealAt(conformance.PurposeSeal, "l")
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, g)
	}
	if !slices.Equal(seen, []uint32{1, 1, 2, 2, 3}) {
		t.Fatalf("generations %v with a limit of 2", seen)
	}
}

// While the root is away, a running instance goes on for the time its keys are cached; a new one is refused with the reason root.
func TestUnderRootTheRootAway(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := startU(t, setup{now: clock, ttl: time.Minute})
	envl, _, err := e.sealAt(conformance.PurposeSeal, "s")
	if err != nil {
		t.Fatal(err)
	}
	e.keys.root.fail.Store(true)
	if _, _, err := e.sealAt(conformance.PurposeSeal, "s"); err != nil {
		t.Fatalf("a cached key does not seal: %v", err)
	}
	if err := e.openAt(conformance.PurposeSeal, "s", envl); err != nil {
		t.Fatalf("a cached key does not open: %v", err)
	}
	other := startU(t, setup{items: e.items, keys: e.keys})
	_, _, err = other.sealAt(conformance.PurposeSeal, "s")
	wantRefusal(t, "a new instance seals", err, connect.CodeUnavailable, seal.ReasonRoot, "")
	wantRefusal(t, "a new instance opens", other.openAt(conformance.PurposeSeal, "s", envl), connect.CodeUnavailable, seal.ReasonRoot, "")
	_, _, err = other.sealAt(conformance.PurposeSeal, "no-key-yet")
	wantRefusal(t, "a new instance makes", err, connect.CodeUnavailable, seal.ReasonRoot, "")
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	_, _, err = e.sealAt(conformance.PurposeSeal, "s")
	wantRefusal(t, "after the cache time", err, connect.CodeUnavailable, seal.ReasonRoot, "")
}

func TestUnderRootAnotherKeyOfTheRootIsRefused(t *testing.T) {
	e := startU(t, setup{})
	if _, _, err := e.sealAt(conformance.PurposeSeal, "s"); err != nil {
		t.Fatal(err)
	}
	e.keys.root.setKeyID("another")
	_, _, err := e.sealAt(conformance.PurposeSeal, "t")
	wantRefusal(t, "a make under another key", err, connect.CodeFailedPrecondition, seal.ReasonRoot, "")
	e.block.Forget()
	_, _, err = e.sealAt(conformance.PurposeSeal, "s")
	wantRefusal(t, "an open under another key", err, connect.CodeFailedPrecondition, seal.ReasonRoot, "")
}

// A wrapped key beside it is not read and does not count: the keys under the root have their own numbers, and Erase takes both kinds.
func TestUnderRootNothingWrappedIsReadAndEraseTakesBoth(t *testing.T) {
	items := newFakeItems()
	wrapped := start(t, setup{items: items})
	oldEnv, _, err := wrapped.sealAt(conformance.PurposeSeal, "s")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := wrapped.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: "s"})); err != nil {
			t.Fatal(err)
		}
	}
	oldMac, _ := wrapped.macOf(t, "s")
	e := startU(t, setup{items: items})
	wantRefusal(t, "an envelope of a wrapped key", e.openAt(conformance.PurposeSeal, "s", oldEnv), connect.CodePermissionDenied, seal.ReasonOpen, "")
	newEnv, g, err := e.sealAt(conformance.PurposeSeal, "s")
	if err != nil || g != 1 {
		t.Fatalf("under the root the line starts at %d, %v, want 1", g, err)
	}
	newMac, proven := e.macOf(t, "s")
	if bytes.Equal(newMac, oldMac) || !proven {
		t.Fatalf("a keyed hash under the root is that of the wrapped key, or does not say proven_wraps (%t)", proven)
	}
	wraps := len(items.keysWith(wrapRoot() + "s/"))
	res, err := e.client.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "s"}))
	if err != nil {
		t.Fatal(err)
	}
	if want := wraps + 2; int(res.Msg.GetWraps()) != want { // the seal key and the mac key under the root
		t.Fatalf("erased %d, want %d", res.Msg.GetWraps(), want)
	}
	for _, k := range items.keysWith("seal/") {
		if strings.Contains(k, "/s/") {
			t.Fatalf("left after Erase: %s", k)
		}
	}
	wantRefusal(t, "what was sealed under an erased key", e.openAt(conformance.PurposeSeal, "s", newEnv), connect.CodePermissionDenied, seal.ReasonOpen, "")
}

// A block that wraps erases the keys under the root too.
func TestAWrappingBlockErasesTheKeysUnderTheRoot(t *testing.T) {
	items := newFakeItems()
	if _, _, err := startU(t, setup{items: items}).sealAt(conformance.PurposeSeal, "s"); err != nil {
		t.Fatal(err)
	}
	res, err := start(t, setup{items: items}).client.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "s"}))
	if err != nil || res.Msg.GetWraps() != 1 || len(items.keysWith("seal/root")) != 0 {
		t.Fatalf("erase: %v, %v, left %q", res, err, items.keysWith("seal/root"))
	}
}

func TestUnderRootABlobOpensOnlyWhereItWasMade(t *testing.T) {
	var mu sync.Mutex
	var told []seal.Event
	observe := func(_ context.Context, ev seal.Event) {
		if ev.Action == seal.EventUntrusted {
			mu.Lock()
			told = append(told, ev)
			mu.Unlock()
		}
	}
	first := startU(t, setup{})
	envl, _, err := first.sealAt(conformance.PurposeSeal, "a")
	if err != nil {
		t.Fatal(err)
	}
	blob := first.items.value(rootItem("a", conformance.PurposeSeal, 1))
	again := func(s setup) *env {
		s.items, s.keys, s.observe = first.items, first.keys, observe
		return startU(t, s)
	}

	elsewhere := again(setup{installation: "elsewhere"})
	before := len(first.items.keysWith("seal/rootkey/"))
	wantRefusal(t, "another installation opens", elsewhere.openAt(conformance.PurposeSeal, "a", envl), connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	_, _, err = elsewhere.sealAt(conformance.PurposeSeal, "a")
	wantRefusal(t, "another installation seals", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	if after := len(first.items.keysWith("seal/rootkey/")); after != before {
		t.Fatalf("another installation made a key: %d items, were %d", after, before)
	}

	for _, c := range []struct{ name, scope, p, key string }{
		{"another scope", "b", conformance.PurposeSeal, rootItem("b", conformance.PurposeSeal, 1)},
		{"another purpose", "a", conformance.PurposeOther, rootItem("a", conformance.PurposeOther, 1)},
		{"another generation", "a", conformance.PurposeSeal, rootItem("a", conformance.PurposeSeal, 2)},
	} {
		first.items.put(c.key, blob)
		e := again(setup{})
		if c.name == "another generation" {
			// The copy does not open as generation 2, so it is passed over for the key of generation 1.
			e.sealGeneration(t, c.scope, 1)
		} else {
			_, _, err := e.sealAt(c.p, c.scope)
			wantRefusal(t, c.name, err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
		}
		if c.name == "another scope" {
			// The envelope of scope a, opened as one of scope b over the copy of a's blob.
			wantRefusal(t, c.name+" opens", e.openAt(c.p, c.scope, envl), connect.CodeFailedPrecondition, seal.ReasonBlob, "")
		}
		rotate := connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: c.p, Scope: c.scope})
		if c.name != "another generation" {
			// A process that has not had the line makes nothing beside items of which none opens: a least generation is the way out.
			_, err := e.client.Rotate(context.Background(), rotate)
			wantRefusal(t, c.name+": rotate", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
			planned := conformance.Purposes()
			for i := range planned {
				if planned[i].Name == c.p {
					planned[i].MinGeneration = 1
				}
			}
			e = again(setup{purposes: planned})
		}
		// A rotation goes past it.
		if _, err := e.client.Rotate(context.Background(), rotate); err != nil {
			t.Fatalf("%s: rotate: %v", c.name, err)
		}
		if _, _, err := e.sealAt(c.p, c.scope); err != nil {
			t.Fatalf("%s: seal after a rotation: %v", c.name, err)
		}
		first.items.remove(c.key)
	}

	// An item that is no data key, of a form that is not known.
	first.items.put(rootItem("junk", conformance.PurposeSeal, 1), []byte{0x08, 0x02, 0x12, 0x01, 'x'})
	mu.Lock()
	told = nil
	mu.Unlock()
	e := again(setup{})
	decrypts := first.keys.root.decryptN.Load()
	for range 2 {
		_, _, err = e.sealAt(conformance.PurposeSeal, "junk")
		wantRefusal(t, "an item of another form", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	}
	if first.keys.root.decryptN.Load() != decrypts {
		t.Fatal("an item of another form was given to the root")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 1 || told[0].Scope != "junk" || told[0].Generation != 1 {
		t.Fatalf("the host was told %v, want the item once", told)
	}
}

func TestUnderRootRewrapIsRefusedAndAMacFindsOnlyWhatExists(t *testing.T) {
	e := startU(t, setup{})
	_, err := e.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
	wantRefusal(t, "rewrap", err, connect.CodeFailedPrecondition, seal.ReasonUnderRoot, "")
	_, err = e.client.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: conformance.PurposeMac, Scope: "s", Label: "l", Existing: true}))
	wantRefusal(t, "a Mac of a key that is not there", err, connect.CodeFailedPrecondition, seal.ReasonCreate, "")
	if got := e.items.keysWith("seal/"); len(got) != 0 {
		t.Fatalf("the store holds %q", got)
	}
}

// The root of the pairs and the root of the data keys are two purposes, and a host with both declares no wrapping key.
func TestUnderRootWithWrappedPairs(t *testing.T) {
	now := func() time.Time { return wClock }
	e := startU(t, setup{purposes: wrappedPurposes(), now: now, installation: wInstall})
	if _, _, err := e.sealAt(conformance.PurposeSeal, "s"); err != nil {
		t.Fatal(err)
	}
	p := e.mint(t, wsES256, "s", wGen)
	res, err := e.signWrapped(p.request("x"))
	if err != nil {
		t.Fatal(err)
	}
	verify(t, p.pub, purpose.ES256, "x", res)
	if e.keys.root.encryptN.Load() != 0 || e.keys.ecdhN.Load() != 0 {
		t.Fatal("the block encrypted, or agreed on a key")
	}
	var roots []string
	for _, d := range seal.KeyPurposesUnderRoot("", "", wrappedPurposes()) {
		if d.Algorithm == purpose.ROOT {
			roots = append(roots, fmt.Sprintf("%s:%v", d.Name, d.Operations))
		}
	}
	if want := []string{"root:[decrypt]", "data-root:[data_key decrypt]"}; !slices.Equal(roots, want) {
		t.Fatalf("the roots are declared as %v, want %v", roots, want)
	}
}

func TestUnderRootOptionsAndDeclarationAreChecked(t *testing.T) {
	purposes := conformance.Purposes()
	decl := seal.KeyPurposesUnderRoot("", "", purposes)
	under := func(o *seal.Options) { o.DataKeys, o.Wraps = seal.DataKeysUnderRoot, 0 }
	if err := tryNew(t, purposes, decl, under); err != nil {
		t.Fatalf("a good host: %v", err)
	}
	for name, c := range map[string]struct {
		decl   []purpose.Declaration
		change func(*seal.Options)
		want   string
	}{
		"Wraps":              {decl, func(o *seal.Options) { under(o); o.Wraps = seal.WrapsProven }, "Wraps:"},
		"WrappingPurpose":    {decl, func(o *seal.Options) { under(o); o.WrappingPurpose = "w" }, "WrappingPurpose:"},
		"WrapDomain":         {decl, func(o *seal.Options) { under(o); o.WrapDomain = "w" }, "WrapDomain:"},
		"ProvenWrapDomain":   {decl, func(o *seal.Options) { under(o); o.ProvenWrapDomain = "w" }, "ProvenWrapDomain:"},
		"Recipients":         {decl, func(o *seal.Options) { under(o); o.Recipients = noRecipients }, "Recipients:"},
		"OpenFirstFormUntil": {decl, func(o *seal.Options) { under(o); o.OpenFirstFormUntil = time.Now() }, "OpenFirstFormUntil:"},
		"the pairs' root":    {decl, func(o *seal.Options) { under(o); o.DataRootPurpose = "kit-seal" }, "the name of the root of the data keys"},
		"a name":             {decl, func(o *seal.Options) { under(o); o.DataRootPurpose = "No" }, "DataRootPurpose:"},
		"no such choice":     {decl, func(o *seal.Options) { o.DataKeys = 7 }, "DataKeys:"},
		"wrapped, a root":    {decl, func(o *seal.Options) { o.DataRootPurpose = "data-root" }, "DataRootPurpose, DataRootKeyID:"},
		"no root declared":   {without(decl, "data-root"), under, "does not serve"},
		"no data_key":        {replace(decl, "data-root", purpose.Decrypt), under, "with data_key"},
		"no decrypt":         {replace(decl, "data-root", purpose.DataKey), under, "with decrypt"},
		"a root that encrypts": {func() []purpose.Declaration {
			out := slices.Clone(decl)
			out[len(out)-1].Operations = []purpose.Operation{purpose.Encrypt, purpose.DataKey, purpose.Decrypt}
			return out
		}(), under, "without encrypt"},
	} {
		if err := tryNew(t, purposes, c.decl, c.change); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, c.want)
		}
	}
	// With wrapped pairs the port knows two roots, which need two names.
	pairs := wrappedPurposes()
	one := func(o *seal.Options) { under(o); o.DataRootPurpose = seal.DefaultRootPurpose }
	if err := tryNew(t, pairs, seal.KeyPurposesUnderRoot("", "", pairs), one); err == nil || !strings.Contains(err.Error(), "the name of the root purpose") {
		t.Errorf("one name for both roots: %v", err)
	}
}
