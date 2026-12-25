package yubikey

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/usbccidtest"
)

// A passing failure of ATTEST after the key was made says nothing against the key: it is made, not served yet, and served once the proof
// is read.
func TestAProofThatCannotBeReadIsTriedAgain(t *testing.T) {
	w := newWorld(t)
	fc, wc := w.addWordCard(pivtest.Options{}, 0xF9, 0x6F00, false)
	r := w.run(cardOptions())
	wc.on = true
	_, err := r.makeKey("root", factoryManagementKey)
	wantOutcome(t, "MakeKey", err, connect.CodeUnavailable, reasonUnread, wasAnswered, partKey)
	publicKey := func() error {
		_, err := r.key.PublicKey(context.Background(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "root"}))
		return err
	}
	attest := func() error {
		_, err := r.key.Attest(context.Background(), connect.NewRequest(&keyv1alpha1.AttestRequest{Purpose: "root"}))
		return err
	}
	unread := func(what string) {
		t.Helper()
		for name, call := range map[string]func() error{"PublicKey": publicKey, "Attest": attest, "Sign": func() error { return r.sign("root", ES384) }} {
			wantRefusal(t, what+": "+name, call(), connect.CodeUnavailable, reasonUnread)
		}
		if s := slotState(t, r.describe(t), "9c"); s.GetKey() != yes || s.GetServed() {
			t.Errorf("%s: slot 9c: %v", what, s)
		}
	}
	served := func(what string) {
		t.Helper()
		if err := publicKey(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := attest(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if s := slotState(t, r.describe(t), "9c"); !s.GetServed() {
			t.Errorf("%s: slot 9c: %v", what, s)
		}
	}
	unread("the same session")
	wc.on = false
	served("the same session")

	// The same for a key that an earlier session made: a session that begins while the card fails serves it later.
	fc.dev.FailNext(usbccidtest.DirOut, usbccid.ErrGone)
	if _, err := r.card.Describe(context.Background(), connect.NewRequest(&cardv1alpha1.DescribeRequest{})); err == nil {
		t.Fatal("the card was not lost")
	}
	wc.on = true
	unread("a new session")
	wc.on = false
	served("a new session")
}

// A card that answers that it has nothing to attest the key with has given its verdict.
func TestAVerdictOfATTESTRefusesTheKey(t *testing.T) {
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{}, 0xF9, 0x6A80, false)
	r := w.run(cardOptions())
	wc.on = true
	_, err := r.makeKey("root", factoryManagementKey)
	wantOutcome(t, "MakeKey", err, connect.CodeFailedPrecondition, reasonAttestation, wasAnswered, partKey)
	wc.on = false
	_, err = r.key.PublicKey(context.Background(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "root"}))
	wantRefusal(t, "PublicKey", err, connect.CodeNotFound, reasonAbsent)
}
