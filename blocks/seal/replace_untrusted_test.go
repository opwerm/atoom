package seal_test

// A Mac whose caller names the generation has no other number to move to. Over a wrap that does not prove its maker it is refused and the
// item stays, unless the purpose says ReplaceUntrusted.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/socket"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

const epoch = uint32(202701)

// epochPurposes are the kit's purposes, with ReplaceUntrusted on the one whose caller names the generation when replace.
func epochPurposes(replace bool) []seal.Purpose {
	out := conformance.Purposes()
	for i := range out {
		if out[i].Name == conformance.PurposeEpoch {
			out[i].ReplaceUntrusted = replace
		}
	}
	return out
}

// item is the value and the version of an item of the stand-in store.
func item(t *testing.T, items *fakeItems, key string) ([]byte, uint64) {
	t.Helper()
	items.mu.Lock()
	defer items.mu.Unlock()
	it, ok := items.items[key]
	if !ok {
		t.Fatalf("no item %s", key)
	}
	return bytes.Clone(it.GetValue()), it.GetVersion()
}

// untrustedCase is a store with a key that an instance made, and something that makes its wrap untrusted for the next instance: a setting
// of that instance that is not right, or another item in its place.
type untrustedCase struct {
	right setup  // the settings under which the wrap opens
	wrong setup  // the settings of the instance that is to meet an untrusted wrap
	key   string // the item of that instance's wrap
	own   []byte // its value as the installation made it
	old   []byte // the hash under the key it holds
}

// makeEpochKey starts an instance with s and hashes once, which makes the key.
func makeEpochKey(t *testing.T, s setup) (*env, []byte) {
	t.Helper()
	e := start(t, s)
	tag, err := e.mac(conformance.PurposeEpoch, "t1", epoch)
	if err != nil {
		t.Fatal(err)
	}
	return e, tag
}

// alone is one installation with one instance and its key.
func alone(t *testing.T) (*env, untrustedCase) {
	t.Helper()
	e, old := makeEpochKey(t, setup{wraps: seal.WrapsProven})
	c := untrustedCase{right: setup{wraps: seal.WrapsProven, keys: e.keys, items: e.items}, key: ownWrap(e, "t1", conformance.PurposeEpoch, "202701"), old: old}
	c.wrong = c.right
	c.own, _ = item(t, e.items, c.key)
	return e, c
}

// copied puts over the wrap of an installation the wrap that another one ("other") made of the same scope, purpose and number.
func copied(t *testing.T, sameKey bool) untrustedCase {
	t.Helper()
	x, c := alone(t)
	s := setup{wraps: seal.WrapsProven, installation: "other"}
	if sameKey {
		s.keys = x.keys
	}
	y, _ := makeEpochKey(t, s)
	v, _ := item(t, y.items, ownWrap(y, "t1", conformance.PurposeEpoch, "202701"))
	overwrite(t, x.items, c.key, v)
	return c
}

var untrustedCases = map[string]func(t *testing.T) untrustedCase{
	"a former maker is not listed": func(t *testing.T) untrustedCase {
		var list []*ecdh.PublicKey
		recipients := func(context.Context) ([]*ecdh.PublicKey, error) { return list, nil }
		a := start(t, setup{wraps: seal.WrapsProven, recipients: recipients})
		b := start(t, setup{wraps: seal.WrapsProven, recipients: recipients, items: a.items})
		list = []*ecdh.PublicKey{a.block.WrappingKey(), b.block.WrappingKey()}
		old, err := a.mac(conformance.PurposeEpoch, "t1", epoch)
		if err != nil {
			t.Fatal(err)
		}
		// A has left: B is alone, and names A a former maker, or does not.
		c := untrustedCase{wrong: setup{wraps: seal.WrapsProven, keys: b.keys, items: a.items}, key: ownWrap(b, "t1", conformance.PurposeEpoch, "202701"), old: old}
		c.right = c.wrong
		c.right.formerMakers = []*ecdh.PublicKey{a.block.WrappingKey()}
		c.own, _ = item(t, a.items, c.key)
		return c
	},
	"another installation name": func(t *testing.T) untrustedCase {
		_, c := alone(t)
		c.wrong.installation = "other"
		return c
	},
	"a wrap copied from another installation": func(t *testing.T) untrustedCase { return copied(t, false) },
	"a wrap copied from another installation with the same key": func(t *testing.T) untrustedCase {
		return copied(t, true)
	},
	"an item that is no wrap": func(t *testing.T) untrustedCase {
		e, c := alone(t)
		overwrite(t, e.items, c.key, []byte("not an item"))
		return c
	},
}

// By default the call is refused and the store is as it was, to the byte. With the settings put right, and the installation's own item
// where another was put in its place, the hash is the old one.
func TestAnUntrustedWrapOfACallersGenerationStays(t *testing.T) {
	for name, make := range untrustedCases {
		t.Run(name, func(t *testing.T) {
			c := make(t)
			var told facts
			s := c.wrong
			s.observe = told.observe
			e := start(t, s)
			before := values(e.items)
			_, version := item(t, e.items, c.key)
			for range 2 {
				_, err := e.mac(conformance.PurposeEpoch, "t1", epoch)
				refusedAs(t, "a hash over an untrusted wrap", err, connect.CodeUnavailable, seal.ReasonWrap)
			}
			if _, now := item(t, e.items, c.key); values(e.items) != before || now != version {
				t.Fatal("the store was written")
			}
			if told.count(seal.EventUntrusted) != 1 || told.count(seal.EventMake) != 0 || told.count(seal.EventWrap) != 0 {
				t.Fatalf("facts: %d untrusted, %d made, %d wraps", told.count(seal.EventUntrusted), told.count(seal.EventMake), told.count(seal.EventWrap))
			}
			if v, _ := item(t, e.items, c.key); !bytes.Equal(v, c.own) {
				overwrite(t, e.items, c.key, c.own)
			}
			got, err := start(t, c.right).mac(conformance.PurposeEpoch, "t1", epoch)
			if err != nil || !bytes.Equal(got, c.old) {
				t.Fatalf("with the settings put right: %v, the old hash: %v", err, bytes.Equal(got, c.old))
			}
		})
	}
}

// With ReplaceUntrusted the instance, alone a recipient, writes its own new key over the item, once; the old hash does not come back. A
// call with existing, and one that the rules do not let make a key, write nothing.
func TestReplaceUntrustedWritesANewKey(t *testing.T) {
	for name, make := range untrustedCases {
		t.Run(name, func(t *testing.T) {
			c := make(t)
			var told facts
			s := c.wrong
			s.purposes, s.observe = epochPurposes(true), told.observe
			noCreate := s
			noCreate.rules = seal.RulesFunc(func(context.Context, seal.Request) (seal.Decision, error) { return seal.Decision{}, nil })
			e := start(t, s)
			before := values(e.items)
			_, err := e.existing(conformance.PurposeEpoch, "t1", epoch)
			refusedAs(t, "with existing", err, connect.CodeUnavailable, seal.ReasonWrap)
			_, err = start(t, noCreate).mac(conformance.PurposeEpoch, "t1", epoch)
			refusedAs(t, "where the rules let no key be made", err, connect.CodeUnavailable, seal.ReasonWrap)
			if values(e.items) != before {
				t.Fatal("the store was written")
			}
			_, version := item(t, e.items, c.key)
			got, err := e.mac(conformance.PurposeEpoch, "t1", epoch)
			if err != nil || bytes.Equal(got, c.old) {
				t.Fatalf("%v, the old hash: %v", err, bytes.Equal(got, c.old))
			}
			if again, err := e.mac(conformance.PurposeEpoch, "t1", epoch); err != nil || !bytes.Equal(again, got) {
				t.Fatalf("the next call: %v", err)
			}
			if _, now := item(t, e.items, c.key); now != version+1 {
				t.Fatalf("version %d after %d", now, version)
			}
			if told.count(seal.EventMake) != 1 || told.count(seal.EventWrap) != 1 {
				t.Fatalf("facts: %d made, %d wraps", told.count(seal.EventMake), told.count(seal.EventWrap))
			}
			right := c.right
			right.purposes = epochPurposes(false)
			if back, err := start(t, right).mac(conformance.PurposeEpoch, "t1", epoch); err == nil && bytes.Equal(back, c.old) {
				t.Fatal("the old hash came back")
			}
		})
	}
}

// With several recipients the item stays, with ReplaceUntrusted or without it.
func TestReplaceUntrustedWithSeveralRecipients(t *testing.T) {
	for _, replace := range []bool{false, true} {
		var list []*ecdh.PublicKey
		recipients := func(context.Context) ([]*ecdh.PublicKey, error) { return list, nil }
		a := start(t, setup{wraps: seal.WrapsProven, recipients: recipients, purposes: epochPurposes(replace)})
		b := start(t, setup{wraps: seal.WrapsProven, recipients: recipients, items: a.items, purposes: epochPurposes(replace)})
		list = []*ecdh.PublicKey{a.block.WrappingKey(), b.block.WrappingKey()}
		if _, err := a.mac(conformance.PurposeEpoch, "t1", epoch); err != nil {
			t.Fatal(err)
		}
		overwrite(t, a.items, ownWrap(a, "t1", conformance.PurposeEpoch, "202701"), []byte("not an item"))
		a.block.Forget()
		before := values(a.items)
		_, err := a.mac(conformance.PurposeEpoch, "t1", epoch)
		refusedAs(t, "with two recipients", err, connect.CodeUnavailable, seal.ReasonWrap)
		if values(a.items) != before {
			t.Fatalf("replace %v: the store was written", replace)
		}
	}
}

// Two instances that meet the same untrusted item at the same time write it once and answer the same hash.
func TestReplaceUntrustedByTwoInstancesAtOnce(t *testing.T) {
	first, c := alone(t)
	overwrite(t, first.items, c.key, []byte("not an item"))
	_, version := item(t, first.items, c.key)
	s := c.right
	s.purposes = epochPurposes(true)
	blocks := []*env{start(t, s), start(t, s)}
	// Each write over the item waits until both are at theirs, so both found it untrusted.
	var mu sync.Mutex
	arrived, both := 0, make(chan struct{})
	hook := func(req *storev1alpha1.TransactRequest) {
		if !slices.ContainsFunc(req.GetPuts(), func(p *storev1alpha1.Put) bool { return string(p.GetKey()) == c.key }) {
			return
		}
		mu.Lock()
		if arrived++; arrived == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(10 * time.Second):
		}
	}
	first.items.beforeTransact.Store(&hook)
	var wg sync.WaitGroup
	tags, errs := [2][]byte{}, [2]error{}
	for i, e := range blocks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tags[i], errs[i] = e.mac(conformance.PurposeEpoch, "t1", epoch)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || !bytes.Equal(tags[0], tags[1]) {
		t.Fatalf("%v, %v, the same hash: %v", errs[0], errs[1], bytes.Equal(tags[0], tags[1]))
	}
	if _, now := item(t, first.items, c.key); arrived != 2 || now != version+1 {
		t.Fatalf("%d writes tried, version %d after %d", arrived, now, version)
	}
}

// ReplaceUntrusted is for a mac purpose whose caller names the generation, and New refuses it anywhere else.
func TestNewRefusesReplaceUntrustedWithoutCallerGeneration(t *testing.T) {
	e := start(t, setup{})
	khc, kstop := socket.InProcess(keyv1alpha1connect.NewKeyStoreServiceHandler(e.keys))
	defer kstop()
	ihc, istop := socket.InProcess(storev1alpha1connect.NewItemServiceHandler(e.items))
	defer istop()
	for name, p := range map[string]seal.Purpose{
		"a mac purpose":        {Name: "m", Use: seal.UseMac, ReplaceUntrusted: true},
		"a seal purpose":       {Name: "s", Use: seal.UseSeal, Code: 1, ReplaceUntrusted: true},
		"a sign purpose":       {Name: "g", Use: seal.UseSign, Algorithm: "ES384", ReplaceUntrusted: true},
		"a seal with a caller": {Name: "c", Use: seal.UseSeal, Code: 1, CallerGeneration: true, ReplaceUntrusted: true},
	} {
		_, err := seal.New(context.Background(), seal.Options{
			Keys:  keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key"),
			Items: storev1alpha1connect.NewItemServiceClient(ihc, "http://store"),
			Rules: seal.AllowAll(), Installation: "i", Wraps: seal.WrapsProven, Purposes: []seal.Purpose{p},
		})
		if err == nil || !strings.Contains(err.Error(), "ReplaceUntrusted") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
