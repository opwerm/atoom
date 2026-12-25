package yubikey

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid"
)

// unlockCall is one Unlock of the test, on the Go path and over RPC.
func unlockCall(ctx context.Context, u Unlocker, pin string, hold PINHold) (*CardError, error) {
	err := u.Unlock(ctx, []byte(pin), hold)
	var cerr *CardError
	errors.As(err, &cerr)
	return cerr, err
}

// What Unlock refuses over RPC it refuses in Go, with the same reason, and the Go error says whether the PIN was sent and what is left.
func TestTheUnlockCallsInGo(t *testing.T) {
	w := newWorld(t)
	card := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	u, ctx := r.s.Unlocker(), context.Background()

	st, err := u.Status(ctx)
	if err != nil || !st.Locked || !st.TriesKnown || st.TriesLeft != 3 {
		t.Fatalf("status %+v, %v", st, err)
	}
	cerr, err := unlockCall(ctx, u, "wrong-1", PINHoldOperation)
	left, said := cerr.TriesLeft()
	if !errors.Is(err, ErrCardWrongSecret) || !cerr.Sent() || !cerr.MayHaveSpentTry() || cerr.MayHaveChanged() || !said || left != 2 {
		t.Fatalf("a wrong PIN: %v, left %d %t", err, left, said)
	}
	if cerr, err = unlockCall(ctx, u, "123", PINHoldOperation); cerr.Reason() != reasonPIN || cerr.Sent() || errors.Is(err, ErrCardWrongSecret) {
		t.Fatalf("a short PIN: %v", err)
	}
	if cerr, err = unlockCall(ctx, u, pivtest.DefaultPIN, PINHold(7)); cerr.Reason() != reasonPIN || cerr.Field() != "hold" || cerr.Sent() {
		t.Fatalf("a hold that is none: %v", err)
	}
	// The key of the declaration wants a touch, so the session form is allowed.
	pin := []byte(pivtest.DefaultPIN)
	if err := u.Unlock(ctx, pin, PINHoldSession); err != nil {
		t.Fatal(err)
	}
	if string(pin) != pivtest.DefaultPIN {
		t.Error("the caller's slice was written")
	}
	if st, err = u.Status(ctx); err != nil || st.Locked {
		t.Fatalf("status after Unlock %+v, %v", st, err)
	}
	if rpc := r.status(t); rpc.GetLocked() {
		t.Error("over RPC the driver is locked")
	}
	if err := u.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err = u.Status(ctx); err != nil || !st.Locked || !st.TriesKnown || st.TriesLeft != 3 {
		t.Fatalf("status after Lock %+v, %v", st, err)
	}

	// Down to the last try: nothing more is sent.
	for range 2 {
		_, _ = unlockCall(ctx, u, "wrong-1", PINHoldOperation)
	}
	before := countINS(card.card, 0x20)
	cerr, err = unlockCall(ctx, u, pivtest.DefaultPIN, PINHoldOperation)
	if !errors.Is(err, ErrCardTooFewTries) || cerr.Sent() || errors.Is(err, ErrCardBlocked) {
		t.Fatalf("one try left: %v", err)
	}
	if n := countINS(card.card, 0x20) - before; n > 2 { // the counter is read, and no PIN is sent
		t.Errorf("%d VERIFY commands for a refused Unlock", n)
	}
	if st, err = u.Status(ctx); err != nil || !st.TriesKnown || st.TriesLeft != 1 {
		t.Fatalf("status at one try %+v, %v", st, err)
	}
}

// The VERIFY that carries the PIN goes out of the driver's buffer, which holds nothing after the call. When it fails there nobody can
// say whether the card got it.
func TestTheBuffersAndTheLostAnswerOfUnlock(t *testing.T) {
	for _, fails := range []bool{false, true} {
		w := newWorld(t)
		s := &stepper{}
		w.addCard(pivtest.Options{}, attestAs{})
		r := w.runSteps(cardOptions(), s)
		var held [][]byte
		s.seen = func(data []byte) error {
			if bytes.Contains(data, []byte(pivtest.DefaultPIN)) {
				held = append(held, data)
				if fails {
					return usbccid.ErrGone
				}
			}
			return nil
		}
		cerr, err := unlockCall(context.Background(), r.s.Unlocker(), pivtest.DefaultPIN, PINHoldOperation)
		s.seen = nil
		if len(held) != 1 || !bytes.Equal(held[0], make([]byte, len(held[0]))) {
			t.Fatalf("%d buffers held the PIN, and one is not cleared", len(held))
		}
		switch {
		case !fails && err != nil:
			t.Fatal(err)
		case fails && (!errors.Is(err, ErrCardOutcomeUnknown) || !errors.Is(err, ErrCardGone) || !cerr.MayHaveSpentTry()):
			t.Fatalf("a lost VERIFY: %v", err)
		case fails && r.s.pin.held():
			t.Error("the driver holds a PIN that the card did not accept")
		}
	}
}

// A context that ended while the call waited for the card: each call says which way it ended.
func TestTheUnlockCallsInGoWithNoCard(t *testing.T) {
	w := newWorld(t)
	s := &stepper{}
	w.addCard(pivtest.Options{}, attestAs{})
	r := w.runSteps(cardOptions(), s)
	u := r.s.Unlocker()

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		ctx := newEndable()
		ctx.end(cause)
		r.s.card <- struct{}{}
		for name, call := range map[string]func() error{
			"Status": func() error { _, err := u.Status(ctx); return err },
			"Unlock": func() error { return u.Unlock(ctx, []byte(pivtest.DefaultPIN), PINHoldOperation) },
			"Lock":   func() error { return u.Lock(ctx) },
		} {
			if err := call(); !errors.Is(err, cause) {
				t.Errorf("%s with %v: %v", name, cause, err)
			}
		}
		<-r.s.card
	}
}
