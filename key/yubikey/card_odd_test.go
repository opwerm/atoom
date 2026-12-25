package yubikey

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/usbccid/usbccidtest"
	"atoom.id/key/yubikey/internal/simtest"
)

// oddVerify answers the VERIFY that carries a PIN with a status word of the test's; the reading of the counter goes to the card.
type oddVerify struct {
	*pivtest.Card
	sw   uint16
	on   bool
	sent int // the VERIFY commands with a PIN
}

func (c *oddVerify) Exchange(apdu []byte) ([]byte, time.Duration) {
	if len(apdu) <= 5 || apdu[1] != 0x20 {
		return c.Card.Exchange(apdu)
	}
	c.sent++
	if !c.on {
		return c.Card.Exchange(apdu)
	}
	return simtest.Answer(c.Card, apdu, c.sw, false)
}

func (w *world) addOddVerify(sw uint16) *oddVerify {
	w.t.Helper()
	fc := w.addCard(pivtest.Options{}, attestAs{})
	card := &oddVerify{Card: fc.card, sw: sw}
	fc.dev = usbccidtest.NewDevice(w.clock, card, usbccidtest.Spec{VendorID: VendorYubico, ProductID: productYubiKey5})
	return card
}

// A VERIFY answered with a word that does not say it was not carried out may have been counted by the card: the outcome is unknown.
// The codes and reasons of the refusal stay, and the PIN is wiped.
func TestAnOddWordToVerifyIsUnknown(t *testing.T) {
	for name, v := range map[string]struct {
		sw      uint16
		unknown bool
	}{"6F00": {0x6F00, true}, "6581": {0x6581, true}, "6400": {0x6400, true}, "6985": {0x6985, false}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			card := w.addOddVerify(v.sw)
			r := w.run(cardOptions())
			card.on = true

			cerr, err := unlockCall(context.Background(), r.s.Unlocker(), pivtest.DefaultPIN, PINHoldOperation)
			if cerr == nil || cerr.Reason() != reasonStore {
				t.Fatalf("got %v", err)
			}
			if errors.Is(err, ErrCardOutcomeUnknown) != v.unknown || cerr.MayHaveSpentTry() != v.unknown {
				t.Errorf("unknown %t, a try may be spent %t", errors.Is(err, ErrCardOutcomeUnknown), cerr.MayHaveSpentTry())
			}
			if r.s.pin.held() || card.sent != 1 {
				t.Errorf("held %t, the PIN was sent %d times", r.s.pin.held(), card.sent)
			}
			wantRefusal(t, "over RPC", r.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_OPERATION), connect.CodeInternal, reasonStore)
			if r.s.pin.held() || card.sent != 2 {
				t.Errorf("held %t, the PIN was sent %d times", r.s.pin.held(), card.sent)
			}
		})
	}
}

// The same of the held PIN that is sent before a use of a key: it is wiped and not sent again.
func TestAnOddWordToTheHeldPINWipesIt(t *testing.T) {
	w := newWorld(t)
	card := w.addOddVerify(0x6F00)
	o := Options{Purposes: []purpose.Declaration{decl("sig", ES384, "9a", "always", "never")}, AllowFactoryDefaults: true}
	r := w.run(o)
	r.ensure(t, "sig", ES384)
	if err := r.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_OPERATION); err != nil {
		t.Fatal(err)
	}
	card.on = true
	wantRefusal(t, "a use of the key", r.sign("sig", ES384), connect.CodeInternal, reasonStore)
	if r.s.pin.held() {
		t.Error("the PIN is still held")
	}
	sent := card.sent
	_ = r.sign("sig", ES384)
	if card.sent != sent {
		t.Error("the PIN was sent again")
	}
}

// The counter beyond 15 is read with a command of its own. When the card is pulled out there, the session ends at once, and the next
// call with the card back succeeds.
func TestACardPulledAtTheExtraReadOfTheTries(t *testing.T) {
	for name, call := range map[string]struct {
		change byte // the command after which the read comes
		nth    int
		do     func(r running) error
	}{
		"Unlock": {0x20, 2, func(r running) error {
			return r.s.Unlocker().Unlock(context.Background(), []byte("wrong-1"), PINHoldOperation)
		}},
		"ChangePin": {0x24, 1, func(r running) error { return r.changePin("wrong-1", testPIN, false) }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.addCard(pivtest.Options{MaxPINTries: 20}, attestAs{})
			w.bus.cut = &cutter{}
			r := w.run(cardOptions())
			seen := 0
			w.bus.cut.Arm(func(ins byte) bool {
				if ins == call.change {
					seen++
				}
				return seen == call.nth && ins == 0xF7
			}, false)
			if err := call.do(r); err == nil {
				t.Fatal("no error")
			}
			if _, pulled := w.bus.cut.disarm(); !pulled {
				t.Fatal("the card was not pulled out: the test looks at the wrong command")
			}
			if r.s.sess != nil {
				t.Error("the session with a card that is gone was kept")
			}
			if err := r.s.Unlocker().Unlock(context.Background(), []byte(pivtest.DefaultPIN), PINHoldOperation); err != nil {
				t.Errorf("the next call: %v", err)
			}
		})
	}
}
