package seal_test

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

func TestNewRefusesAnOpenTimeoutOutsideItsBounds(t *testing.T) {
	purposes := conformance.Purposes()
	for _, d := range []time.Duration{0, seal.MinOpenTimeout, seal.DefaultOpenTimeout, seal.MaxOpenTimeout} {
		if err := tryNew(t, purposes, seal.KeyPurposes("", purposes), func(o *seal.Options) { o.OpenTimeout = d }); err != nil {
			t.Errorf("%s: %v", d, err)
		}
	}
	for _, d := range []time.Duration{-time.Second, time.Nanosecond, seal.MinOpenTimeout - 1, seal.MaxOpenTimeout + 1} {
		if err := tryNew(t, purposes, seal.KeyPurposes("", purposes), func(o *seal.Options) { o.OpenTimeout = d }); err == nil || !strings.Contains(err.Error(), "OpenTimeout") {
			t.Errorf("%s: %v", d, err)
		}
	}
}

// A driver that does not answer holds a call that has no deadline of its own for Options.OpenTimeout, not for the default. The first call
// is the one that hangs, so that no call has to succeed within the short bound.
func TestAStoreOrAKeyPortThatHangsEndsAtTheOpenTimeout(t *testing.T) {
	ends := func(t *testing.T, call func() error) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			return err
		case <-time.After(seal.DefaultOpenTimeout * 3 / 4):
			t.Fatal("the call is still waiting")
			return nil
		}
	}
	t.Run("a data key", func(t *testing.T) {
		e := start(t, setup{openTimeout: time.Second})
		e.items.lostGet = make(chan struct{})
		part := "/hang/"
		e.items.loseGet.Store(&part)
		err := ends(t, func() error {
			_, _, err := e.sealAt(conformance.PurposeSeal, "hang")
			return err
		})
		wantRefusal(t, "seal", err, connect.CodeUnavailable, seal.ReasonStore, "")
	})
	t.Run("a wrapped pair", func(t *testing.T) {
		e := startW(t, setup{openTimeout: time.Second})
		p := e.mint(t, wsES256, "s", wGen)
		_, release := e.keys.root.hold()
		defer release()
		err := ends(t, func() error {
			_, err := e.signWrapped(proto.CloneOf(p.request("c")))
			return err
		})
		wantBound(t, "sign", err)
		err = ends(t, func() error {
			r := p.request("c")
			_, err := e.client.CheckWrapped(t.Context(), connect.NewRequest(&sealv1alpha1.CheckWrappedRequest{
				Purpose: r.Purpose, Scope: r.Scope, Domain: r.Domain, Installation: r.Installation, Generation: r.Generation, Blob: r.Blob, Kid: r.Kid, Algorithm: "ES256",
			}))
			return err
		})
		wantBound(t, "check", err)
	})
}

// wantBound is the answer of a wrapped open that the bound ended: the deadline, or the root's refusal when the key port answered the end
// of the bound before the block's own context saw it.
func wantBound(t *testing.T, name string, err error) {
	t.Helper()
	if connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		return
	}
	wantRefusal(t, name, err, connect.CodeUnavailable, seal.ReasonRoot, "")
}
