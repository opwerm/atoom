package yubikey

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
)

// CheckPuk: a PUK is proven and stays as it is.

func pukTries(t *testing.T, r running) int32 {
	t.Helper()
	return r.describe(t).GetPuk().GetTriesLeft()
}

// A right PUK spends nothing and gives the tries back, a wrong one costs a try, the last try is kept unless it is asked for, and a blocked
// PUK is not sent. The value is the same after every check.
func TestCheckPukAndItsTries(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{PUK: testPUK}, attestAs{})
	r := w.run(cardOptions())
	want := func(what string, n int32) {
		t.Helper()
		if got := pukTries(t, r); got != n {
			t.Fatalf("%s: %d tries of the PUK, want %d", what, got, n)
		}
	}
	wrong := func(last bool) *cardv1alpha1.CardOutcome {
		t.Helper()
		return wantOutcome(t, "a wrong PUK", r.checkPuk("wrong-00", last), connect.CodePermissionDenied, reasonPUK, wasAnswered, partPUKTries)
	}
	if err := r.checkPuk(testPUK, false); err != nil {
		t.Fatal(err)
	}
	want("right", 3)
	if out := wrong(false); out.GetTriesLeft() != 2 {
		t.Errorf("%v", out)
	}
	want("wrong", 2)
	if err := r.checkPuk(testPUK, false); err != nil {
		t.Fatal(err)
	}
	want("right after wrong", 3)
	wrong(false)
	wrong(false)
	sent := countINS(c.card, 0x24)
	wantOutcome(t, "one try left", r.checkPuk(testPUK, false), connect.CodeFailedPrecondition, reasonPUKRetries, sentNothing)
	if countINS(c.card, 0x24) != sent {
		t.Error("the PUK was sent on its last try")
	}
	want("refused", 1)
	if err := r.checkPuk(testPUK, true); err != nil {
		t.Fatalf("the last try, allowed: %v", err)
	}
	want("right on the last try", 3)
	wrong(false)
	wrong(false)
	out := wantOutcome(t, "a wrong last try", r.checkPuk("wrong-00", true), connect.CodeFailedPrecondition, reasonPUKBlocked, wasAnswered, partPUKTries)
	if out.TriesLeft == nil || out.GetTriesLeft() != 0 {
		t.Errorf("%v", out)
	}
	sent = countINS(c.card, 0x24)
	wantOutcome(t, "blocked", r.checkPuk(testPUK, true), connect.CodeFailedPrecondition, reasonPUKBlocked, sentNothing)
	if countINS(c.card, 0x24) != sent {
		t.Error("a blocked PUK was sent")
	}
	want("blocked", 0)
	pivtest.RequireNoForbidden(t, c.card)
}

// The values that the driver would not take as new ones are checked all the same: the factory PUK, and one of another tool that is not
// printable. What is no PUK on any card is refused before anything is sent.
func TestCheckPukOfAValueTheDriverWouldNotSet(t *testing.T) {
	for name, puk := range map[string]string{"factory": factoryPUK, "not printable": "\x00\x01\x80\xfe\x7f\n", "eight octets of another tool": "\x80\x20\xff\x40\x50\x60\x70\x08"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			o := pivtest.Options{PUK: puk}
			if puk == factoryPUK {
				o.PUK = ""
			}
			w.addCard(o, attestAs{})
			r := w.run(cardOptions())
			for range 2 { // the value is the same after a check
				if err := r.checkPuk(puk, false); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	before := len(c.card.Log())
	for _, puk := range []string{"", "12345", "123456789", "1234567\xff"} {
		wantOutcome(t, "CheckPuk", r.checkPuk(puk, true), connect.CodeInvalidArgument, reasonPUK, sentNothing)
	}
	if len(c.card.Log()) != before {
		t.Error("the card was used")
	}
}

// A card that refuses the value as a new one (a rule of its own, as a PIN-complexity setting would) says nothing of whether it is the PUK.
// The outcome says what the counter says.
func TestCheckPukOfAValueThatTheCardRefusesAsNew(t *testing.T) {
	for _, sw := range []uint16{0x6985, 0x6A80} {
		w := newWorld(t)
		_, wc := w.addWordCard(pivtest.Options{}, 0x24, sw, false)
		r := w.run(cardOptions())
		wc.on = true
		out := wantOutcome(t, "CheckPuk", r.checkPuk(factoryPUK, false), connect.CodeFailedPrecondition, reasonValue, wasAnswered)
		if out.TriesLeft == nil || out.GetTriesLeft() != 3 {
			t.Errorf("%04X: %v", sw, out)
		}
	}
}

// CheckPuk wipes nothing that the driver holds: the PIN stays.
func TestCheckPukKeepsTheHeldPIN(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.checkPuk(factoryPUK, false); err != nil {
		t.Fatal(err)
	}
	if r.checkPuk("wrong-00", false) == nil {
		t.Fatal("a wrong PUK was taken")
	}
	if r.status(t).GetLocked() {
		t.Error("the driver dropped the PIN")
	}
}

// A ChangePuk that stopped half way, before or after the card took it, is finished with CheckPuk: the new value first, then the old one,
// once each. At most one try is spent and the right check gives it back.
func TestAStoppedChangeOfThePUKIsFinishedWithCheckPuk(t *testing.T) {
	for _, carried := range []bool{false, true} {
		w := newWorld(t)
		w.bus.cut = &cutter{}
		w.addCard(pivtest.Options{}, attestAs{})
		r := w.run(cardOptions())
		c := goSetup(t, r.s)
		ctx := context.Background()
		old, next := []byte(factoryPUK), []byte(testPUK)
		// Find the command, then cut the card right before or right after it.
		w.bus.cut.arm(-1, false)
		if err := c.CheckPuk(ctx, old, false); err != nil {
			t.Fatal(err)
		}
		seen, _ := w.bus.cut.disarm()
		at := -1
		for i, ins := range seen {
			if ins == 0x24 {
				at = i
			}
		}
		w.bus.cut.arm(at, carried)
		err := c.ChangePuk(ctx, old, next, false)
		w.bus.cut.disarm()
		if !errors.Is(err, ErrCardOutcomeUnknown) {
			t.Fatalf("carried %t: %v", carried, err)
		}
		on := next
		if err := c.CheckPuk(ctx, next, false); err != nil {
			if carried || !errors.Is(err, ErrCardWrongSecret) {
				t.Fatalf("carried %t: %v", carried, err)
			}
			if n := pukTries(t, r); n != 2 {
				t.Errorf("%d tries after one wrong check", n)
			}
			if err := c.CheckPuk(ctx, old, false); err != nil {
				t.Fatal(err)
			}
			on = old
		} else if !carried {
			t.Fatal("the new PUK is on a card that never took it")
		}
		if n := pukTries(t, r); n != 3 {
			t.Errorf("carried %t: %d tries, want 3", carried, n)
		}
		if string(on) == string(old) {
			if err := c.ChangePuk(ctx, old, next, false); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.CheckPuk(ctx, next, false); err != nil {
			t.Fatalf("carried %t: the new PUK at the end: %v", carried, err)
		}
	}
}
