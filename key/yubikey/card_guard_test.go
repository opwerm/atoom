package yubikey

import (
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
)

// What protects the PIN and the counter of its tries: no PIN is held unchecked, none is sent on the last try, and a caller that guesses
// gets no new tries.

// onceKey is a driver with one key, "a", with PIN once and no touch, made on a card of the options.
func onceKey(t *testing.T, o pivtest.Options) (*world, *fakeCard, running) {
	t.Helper()
	w := newWorld(t)
	c := w.addCard(o, attestAs{})
	opts := cardOptions()
	opts.Purposes = []purpose.Declaration{decl("a", ES384, "9a", "once", "never")}
	r := w.run(opts)
	if _, err := r.makeKey("a", factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	return w, c, r
}

func triesLeft(t *testing.T, r running) int32 {
	t.Helper()
	return r.describe(t).GetPin().GetTriesLeft()
}

// wrongPINBelowTheDriver spends a try of the PIN as something that is not the driver would: the driver does not learn of it.
func wrongPINBelowTheDriver(c *fakeCard) {
	c.card.Exchange([]byte{0, 0x20, 0, 0x80, 8, 'n', 'o', 't', '-', 'i', 't', 0xFF, 0xFF})
}

// Every Unlock is checked by the card, also while the PIN is verified: a wrong PIN is refused and never held.
func TestAWrongPINIsRefusedAlsoWhileThePINIsVerified(t *testing.T) {
	_, _, r := onceKey(t, pivtest.Options{})
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.sign("a", ES384); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, "a wrong second Unlock", r.doUnlock("typo-99", holdOperation), connect.CodePermissionDenied, reasonPIN)
	if !r.status(t).GetLocked() {
		t.Error("the driver holds a PIN that the card refused")
	}
	if n := triesLeft(t, r); n != 2 {
		t.Errorf("%d tries left, want 2", n)
	}
	wantRefusal(t, "sign", r.sign("a", ES384), connect.CodeFailedPrecondition, reasonLocked)
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.sign("a", ES384); err != nil {
		t.Fatal(err)
	}
}

// A held PIN is sent only when the card says that a try is to spare.
func TestAHeldPINIsNotSentWithoutATryToSpare(t *testing.T) {
	for _, v := range []struct {
		name, reason string
		wrong        int
		left         int32
	}{
		{"one try left", reasonRetries, 2, 1},
		{"blocked", reasonBlocked, 3, 0},
	} {
		// The key "root" has PIN always: the held PIN is sent right before each use.
		w := newWorld(t)
		c := w.addCard(pivtest.Options{}, attestAs{})
		r := w.run(cardOptions())
		if _, err := r.makeKey("root", factoryManagementKey); err != nil {
			t.Fatal(err)
		}
		if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
			t.Fatal(err)
		}
		for range v.wrong {
			wrongPINBelowTheDriver(c)
		}
		err := r.sign("root", ES384)
		wantRefusal(t, v.name, err, connect.CodeFailedPrecondition, v.reason)
		if !strings.Contains(err.Error(), "Unlock again") {
			t.Errorf("%s: the refusal does not say what to do: %v", v.name, err)
		}
		if !r.status(t).GetLocked() {
			t.Errorf("%s: the PIN is still held", v.name)
		}
		if n := triesLeft(t, r); n != v.left {
			t.Errorf("%s: %d tries left, want %d: the held PIN was sent", v.name, n, v.left)
		}
	}
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{}, 0x20, 0x6F00, false)
	r := w.run(cardOptions())
	if _, err := r.makeKey("root", factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	wc.on = true
	wantRefusal(t, "an unknown counter", r.sign("root", ES384), connect.CodeFailedPrecondition, reasonRetries)
}

// A refused ChangePin wipes the held PIN. Were it kept, the next use of a key would reset the counter of the card, and the PIN could be
// guessed without end.
func TestARefusedChangeOfThePINWipesTheHeldPIN(t *testing.T) {
	_, _, r := onceKey(t, pivtest.Options{})
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.sign("a", ES384); err != nil {
		t.Fatal(err)
	}
	for _, left := range []int32{2, 1} {
		out := wantOutcome(t, "a guess", r.changePin("wrong-0", testPIN, false), connect.CodePermissionDenied, reasonPIN, wasAnswered, partPINTries)
		if out.GetTriesLeft() != left {
			t.Fatalf("%v, want %d tries left", out, left)
		}
		if !r.status(t).GetLocked() {
			t.Fatal("the driver still holds the PIN")
		}
		wantRefusal(t, "sign after a guess", r.sign("a", ES384), connect.CodeFailedPrecondition, reasonLocked)
		if n := triesLeft(t, r); n != left {
			t.Fatalf("%d tries left, want %d: the counter was reset", n, left)
		}
	}

	// A change that the card refuses for the new value wipes it too.
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{}, 0x24, 0x6985, false)
	r = w.run(cardOptions())
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	wc.on = true
	wantOutcome(t, "ChangePin", r.changePin(factoryPIN, testPIN, false), connect.CodeFailedPrecondition, reasonValue, wasAnswered)
	if !r.status(t).GetLocked() {
		t.Error("the driver still holds the PIN")
	}
}
