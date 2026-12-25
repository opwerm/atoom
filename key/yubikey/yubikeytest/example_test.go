package yubikeytest_test

import (
	"context"
	"errors"
	"testing"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
)

// The birth of a card, as a program that sets one up writes it, with the card pulled out in the middle. The values are made up.
func TestExampleBirthOfACard(t *testing.T) {
	ctx := context.Background()
	sim := yubikeytest.New(t, yubikeytest.Options{})
	setup, err := sim.Service().CardSetup()
	if err != nil {
		t.Fatal(err)
	}
	pin, puk, key := []byte("7391-pin"), []byte("8264-puk"), []byte("host-made management key")
	factoryPIN, factoryPUK := []byte(pivtest.DefaultPIN), []byte(pivtest.DefaultPUK)

	if err := setup.ChangePin(ctx, factoryPIN, pin, false); err != nil {
		t.Fatal(err)
	}

	// The card is pulled out after it changed the PUK and before it could say so.
	sim.PullAfter(yubikeytest.Point{Command: yubikeytest.ChangeReference})
	err = setup.ChangePuk(ctx, factoryPUK, puk, false)
	if !errors.Is(err, yubikey.ErrCardOutcomeUnknown) {
		t.Fatalf("a card pulled in the middle: %v", err)
	}
	if err := setup.ChangePuk(ctx, factoryPUK, puk, false); !errors.Is(err, yubikey.ErrCardGone) {
		t.Fatalf("with no card: %v", err)
	}
	sim.Insert()

	// The right decision: prove the new value first, then the old one, and change only if the old one is there.
	err = setup.CheckPuk(ctx, puk, false)
	if errors.Is(err, yubikey.ErrCardWrongSecret) {
		if err = setup.CheckPuk(ctx, factoryPUK, false); err == nil {
			err = setup.ChangePuk(ctx, factoryPUK, puk, false)
		}
	}
	if err != nil {
		t.Fatal(err)
	}

	if err := setup.SetManagementKey(ctx, pivtest.DefaultManagementKey, key); err != nil {
		t.Fatal(err)
	}

	st := sim.State()
	if !sim.PINIs(pin) || !sim.PUKIs(puk) || !sim.ManagementKeyIs(key) || st.PIN.Factory || st.PUK.Factory || st.ManagementKeyFactory {
		t.Fatalf("the card is not as born: %+v", st)
	}
	if st.PUK.TriesLeft != st.PUK.Tries {
		t.Errorf("PUK tries %d of %d", st.PUK.TriesLeft, st.PUK.Tries)
	}
}
