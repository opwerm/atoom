package seal_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// facts keeps the actions that a block tells.
type facts struct {
	mu  sync.Mutex
	all []seal.Event
}

func (f *facts) observe(_ context.Context, e seal.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.all = append(f.all, e)
}

func (f *facts) count(action string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.all {
		if e.Action == action {
			n++
		}
	}
	return n
}

func (e *env) existing(p, scope string, g uint32) ([]byte, error) {
	res, err := e.client.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: p, Scope: scope, Label: "l", Input: []byte("in"), Generation: g, Existing: true}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetMac(), nil
}

// The answer of a Mac says whether its data key is one of proven wraps: the token block believes no proof without it.
func TestAMacSaysHowItsDataKeyIsWrapped(t *testing.T) {
	for form, want := range map[seal.WrapForm]bool{seal.WrapsFirstForm: false, seal.WrapsProven: true} {
		e := start(t, setup{wraps: form})
		res, err := e.client.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: conformance.PurposeMac, Scope: "t1", Label: "l", Input: []byte("in")}))
		if err != nil || res.Msg.GetProvenWraps() != want {
			t.Errorf("%v: proven_wraps = %v, %v", form, res.Msg.GetProvenWraps(), err)
		}
	}
}

func refusedAs(t *testing.T, what string, err error, code connect.Code, reason string) {
	t.Helper()
	if connect.CodeOf(err) != code || reasonOf(err) != reason {
		t.Fatalf("%s: %v, want %s/%s", what, err, code, reason)
	}
}

// overwrite puts a value over an item.
func overwrite(t *testing.T, items *fakeItems, key string, value []byte) {
	t.Helper()
	if _, err := items.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{
		Puts: []*storev1alpha1.Put{{Key: []byte(key), Value: value}},
	})); err != nil {
		t.Fatal(err)
	}
}

func ownWrap(e *env, scope, p, generation string) string {
	return "seal/wrap2/" + scope + "/" + p + "/" + generation + "/" + e.block.Recipient()
}

// Existing raises no line to its floor.
func TestMacWithExistingRaisesNoLine(t *testing.T) {
	old := start(t, setup{wraps: seal.WrapsProven})
	if _, err := old.mac(conformance.PurposeMac, "t1", 0); err != nil {
		t.Fatal(err)
	}
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == conformance.PurposeMac {
			purposes[i].MinGeneration = 3
		}
	}
	e := start(t, setup{wraps: seal.WrapsProven, keys: old.keys, items: old.items, purposes: purposes})
	snap := values(e.items)
	_, err := e.existing(conformance.PurposeMac, "t1", 0)
	refusedAs(t, "below the floor", err, connect.CodeUnavailable, seal.ReasonRotate)
	if values(e.items) != snap {
		t.Fatal("a Mac with existing moved the line")
	}
}

// A key port that fails says nothing about a wrap: it is asked again at the next call.
func TestAFailureOfTheKeyPortIsNotRemembered(t *testing.T) {
	e := start(t, setup{wraps: seal.WrapsProven})
	envl := e.seal(t, "t1", "v")
	e.block.Forget()
	e.keys.fail.Store(true)
	_, err := e.open("t1", envl)
	refusedAs(t, "with the port down", err, connect.CodeUnavailable, seal.ReasonKey)
	e.keys.fail.Store(false)
	if got, err := e.open("t1", envl); err != nil || got != "v" {
		t.Fatalf("%q, %v", got, err)
	}
}

// A list of recipients that cannot be read is a failure, not a wrap without a maker: nothing is told and nothing remembered.
func TestAFailingRecipientsIsNotUntrusted(t *testing.T) {
	var fail bool
	var list []*ecdh.PublicKey
	recipients := func(context.Context) ([]*ecdh.PublicKey, error) {
		if fail {
			return nil, errors.New("no list")
		}
		return list, nil
	}
	var told facts
	maker := start(t, setup{wraps: seal.WrapsProven, recipients: recipients})
	e := start(t, setup{wraps: seal.WrapsProven, recipients: recipients, items: maker.items, observe: told.observe})
	list = []*ecdh.PublicKey{maker.block.WrappingKey(), e.block.WrappingKey()}
	envl := maker.seal(t, "t1", "v")
	fail = true
	if _, err := e.open("t1", envl); err == nil || reasonOf(err) == seal.ReasonOpen {
		t.Fatalf("with no list: %v", err)
	}
	if n := told.count(seal.EventUntrusted); n != 0 {
		t.Fatalf("told %d times of an untrusted wrap", n)
	}
	fail = false
	if got, err := e.open("t1", envl); err != nil || got != "v" {
		t.Fatalf("%q, %v", got, err)
	}
}

// When the current generation turns untrusted after the process took it, Mac waits for a rotation, and a new process goes on under the
// newest that proves its maker.
func TestMacWhenTheCurrentGenerationTurnsUntrusted(t *testing.T) {
	e := start(t, setup{wraps: seal.WrapsProven})
	first, err := e.mac(conformance.PurposeMac, "t1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeMac, Scope: "t1"})); err != nil {
		t.Fatal(err)
	}
	overwrite(t, e.items, ownWrap(e, "t1", conformance.PurposeMac, "2"), []byte("garbled"))
	e.block.DropCachedKey("t1", conformance.PurposeMac, 2)
	_, err = e.mac(conformance.PurposeMac, "t1", 0)
	refusedAs(t, "the process that had taken 2", err, connect.CodeUnavailable, seal.ReasonRotate)
	fresh := start(t, setup{wraps: seal.WrapsProven, keys: e.keys, items: e.items})
	got, err := fresh.mac(conformance.PurposeMac, "t1", 0)
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("the hash under generation 1: %v", err)
	}
}
