package yubikeytest_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
)

func born(t *testing.T) (*yubikeytest.Sim, yubikey.CardSetup, []byte) {
	t.Helper()
	sim := yubikeytest.New(t, yubikeytest.Options{})
	setup, err := sim.Service().CardSetup()
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("host-made management key")
	if err := setup.SetManagementKey(context.Background(), pivtest.DefaultManagementKey, key); err != nil {
		t.Fatal(err)
	}
	return sim, setup, key
}

func TestPullBefore(t *testing.T) {
	ctx := context.Background()
	sim, setup, _ := born(t)
	sim.PullBefore(yubikeytest.Point{Command: yubikeytest.ChangeReference})
	err := setup.ChangePin(ctx, []byte(pivtest.DefaultPIN), []byte("7391-pin"), false)
	var cerr *yubikey.CardError
	if !errors.As(err, &cerr) || !sim.Pulled() {
		t.Fatalf("got %v, pulled %t", err, sim.Pulled())
	}
	sim.Insert()
	if !sim.PINIs([]byte(pivtest.DefaultPIN)) || sim.Received(yubikeytest.ChangeReference) != 0 {
		t.Error("the card got the command")
	}
	// The second command from now: the first one is carried out.
	sim.PullBefore(yubikeytest.Point{N: 2})
	if _, err := setup.Describe(ctx); err == nil || !sim.Pulled() {
		t.Fatalf("got %v, pulled %t", err, sim.Pulled())
	}
	sim.Insert()
	if _, err := setup.Describe(ctx); err != nil {
		t.Fatalf("after the card is back: %v", err)
	}
}

func TestAnswerAndNoTouch(t *testing.T) {
	ctx := context.Background()
	sim, setup, key := born(t)

	sim.Answer(yubikeytest.Point{Command: yubikeytest.ChangeReference}, 0x6983, false)
	err := setup.CheckPuk(ctx, []byte(pivtest.DefaultPUK), false)
	if !errors.Is(err, yubikey.ErrCardBlocked) || errors.Is(err, yubikey.ErrCardWrongSecret) {
		t.Fatalf("got %v", err)
	}
	if err := setup.CheckPuk(ctx, []byte(pivtest.DefaultPUK), false); err != nil {
		t.Fatalf("one answer only: %v", err)
	}

	sim.NoTouch()
	if _, err := setup.MakeKey(ctx, "root", key); !errors.Is(err, yubikey.ErrCardNoTouch) {
		t.Fatalf("with no touch: %v", err)
	}
	sim.Touch()
	made, err := setup.MakeKey(ctx, "root", key)
	if err != nil || made.Slot != "9c" {
		t.Fatalf("with a touch: %+v, %v", made, err)
	}

	// A new start of the program over the same card adopts the key.
	if _, err := sim.Restart().CardSetup(); err != nil {
		t.Fatal(err)
	}
}

func TestUnlockOverTheSimulation(t *testing.T) {
	ctx := context.Background()
	sim := yubikeytest.New(t, yubikeytest.Options{Card: pivtest.Options{PIN: "7391-pin", MaxPINTries: 5}})
	u := sim.Service().Unlocker()
	err := u.Unlock(ctx, []byte("wrong-1"), yubikey.PINHoldOperation)
	var cerr *yubikey.CardError
	if !errors.As(err, &cerr) || !errors.Is(err, yubikey.ErrCardWrongSecret) {
		t.Fatalf("got %v", err)
	}
	if left, ok := cerr.TriesLeft(); !ok || left != 4 || sim.State().PIN.TriesLeft != 4 {
		t.Errorf("tries left %d %t, the card says %d", left, ok, sim.State().PIN.TriesLeft)
	}
	// The card gets the PIN and is pulled before it answers: the PIN was right, so its counter is full again.
	sim.PullAfter(yubikeytest.Point{Command: yubikeytest.Verify, N: 2}) // the first reads the counter
	if err := u.Unlock(ctx, []byte("7391-pin"), yubikey.PINHoldOperation); !errors.Is(err, yubikey.ErrCardOutcomeUnknown) {
		t.Fatalf("got %v", err)
	}
	sim.Insert()
	st, err := u.Status(ctx)
	if err != nil || !st.Locked || !st.TriesKnown || st.TriesLeft != 5 {
		t.Fatalf("status %+v, %v", st, err)
	}
}

func TestNothingPrintsAValue(t *testing.T) {
	o := yubikeytest.Options{Card: pivtest.Options{PIN: "7391-pin", PUK: "8264-puk"}}
	sim := yubikeytest.New(t, o)
	printed := fmt.Sprintf("%v %+v %#v %s %v %+v %v", sim, sim, sim, sim, o, o, sim.State())
	for _, value := range []string{"7391", "8264"} {
		if strings.Contains(printed, value) {
			t.Error("a value of the card was printed")
		}
	}
}
