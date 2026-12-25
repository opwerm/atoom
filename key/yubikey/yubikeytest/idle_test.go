package yubikeytest_test

import (
	"context"
	"crypto/sha512"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
)

// The options that are given are the driver's as they are: no card service where the program turns none on.
func TestTheGivenOptionsAreUsed(t *testing.T) {
	o := yubikeytest.Options{Service: &yubikey.Options{Purposes: []purpose.Declaration{{Name: "sig", Algorithm: yubikey.ES384,
		Operations: []purpose.Operation{purpose.Sign}, Slot: "9a", PINPolicy: "always", TouchPolicy: "never"}},
		AllowFactoryDefaults: true, PortPath: "3-1.4", Serial: 1234567}}
	sim := yubikeytest.New(t, o)
	if _, err := sim.Service().CardSetup(); !errors.Is(err, yubikey.ErrCardOff) {
		t.Fatalf("CardSetup with no card service: %v", err)
	}
	if o.Service.Card != nil || o.Service.Logger != nil {
		t.Error("the caller's options were written")
	}
	// And the defaults of the package have it on.
	if _, err := yubikeytest.New(t, yubikeytest.Options{}).Service().CardSetup(); err != nil {
		t.Fatal(err)
	}
}

// A PIN held for the session is wiped when the idle time has passed on the simulated clock.
func TestAdvancePastTheIdleTime(t *testing.T) {
	ctx := context.Background()
	sim, setup, key := born(t)
	if _, err := setup.MakeKey(ctx, "root", key); err != nil {
		t.Fatal(err)
	}
	s := sim.Service()
	u := s.Unlocker()
	digest := sha512.Sum384([]byte("atoom"))
	sign := func() error {
		_, err := s.Sign(ctx, connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "root", Algorithm: yubikey.ES384, Digest: digest[:]}))
		return err
	}
	if err := u.Unlock(ctx, []byte("123456"), yubikey.PINHoldSession); err != nil {
		t.Fatal(err)
	}
	sim.Advance(yubikey.DefaultPINIdle - time.Minute)
	if err := sign(); err != nil {
		t.Fatalf("inside the idle time: %v", err)
	}
	sim.Advance(yubikey.DefaultPINIdle - time.Minute) // counted from the use above
	if st, err := u.Status(ctx); err != nil || st.Locked {
		t.Fatalf("status inside the idle time: %+v, %v", st, err)
	}
	sim.Advance(2 * time.Minute)
	verifies := sim.Received(yubikeytest.Verify)
	err := sign()
	if reason, _ := refusal.Reason(err); reason != "locked" {
		t.Fatalf("after the idle time: %v", err)
	}
	if sim.Received(yubikeytest.Verify) != verifies {
		t.Error("the PIN was sent after its idle time")
	}
	if st, err := u.Status(ctx); err != nil || !st.Locked {
		t.Fatalf("status after the idle time: %+v, %v", st, err)
	}

	// At the idle time itself the real driver's timer has wiped the PIN: the simulation does the same.
	if err := u.Unlock(ctx, []byte("123456"), yubikey.PINHoldSession); err != nil {
		t.Fatal(err)
	}
	sim.Advance(yubikey.DefaultPINIdle)
	if st, err := u.Status(ctx); err != nil || !st.Locked {
		t.Fatalf("status at the idle time: %+v, %v", st, err)
	}
}
