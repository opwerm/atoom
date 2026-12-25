package yubikey

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/prototext"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
)

// changing is one call that changes the card, from the state it needs.
type changing struct {
	name    string
	options pivtest.Options
	ready   func(t *testing.T, w *world, c *fakeCard, r running) // brings the card to the state before the call
	touches int                                                  // how many touches the call takes
	noPIN   bool                                                 // the state of the call leaves the driver locked
	call    func(r running) error
	inGo    func(ctx context.Context, c CardSetup) error // the same call in Go
	sends   byte                                         // the INS of the command that changes the card
	parts   []cardv1alpha1.CardPart
}

var placeholder = bytes.Repeat([]byte("placeholder "), 60) // 720 octets: PUT DATA in three parts

func changingCalls() []changing {
	touchKey := pivtest.Options{ManagementKey: hostKey, ManagementKeyTouch: true}
	var spki []byte // of the key that root made last
	root := func(t *testing.T, _ *world, c *fakeCard, r running) {
		t.Helper()
		c.card.Touch(time.Second)
		k, err := r.makeKey("root", hostKey)
		if err != nil {
			t.Fatal(err)
		}
		spki = k.GetSpkiDer()
	}
	write := func(m *cardv1alpha1.WriteCertificateRequest) func(r running) error {
		return func(r running) error {
			m.ManagementKey = bytes.Clone(hostKey)
			return r.writeCertificate(m)
		}
	}
	return []changing{
		{name: "ChangePin", inGo: func(ctx context.Context, c CardSetup) error {
			return c.ChangePin(ctx, []byte(factoryPIN), []byte(testPIN), false)
		},
			call: func(r running) error { return r.changePin(factoryPIN, testPIN, false) }, sends: 0x24,
			parts: []cardv1alpha1.CardPart{partPIN, partPINTries}},
		{name: "ChangePuk", inGo: func(ctx context.Context, c CardSetup) error {
			return c.ChangePuk(ctx, []byte(factoryPUK), []byte(testPUK), false)
		},
			call: func(r running) error { return r.changePuk(factoryPUK, testPUK, false) }, sends: 0x24,
			parts: []cardv1alpha1.CardPart{partPUK, partPUKTries}},
		// A try of the PUK is used first, so that the check has something to give back.
		{name: "CheckPuk", ready: func(t *testing.T, _ *world, _ *fakeCard, r running) {
			t.Helper()
			if r.checkPuk("wrong-00", false) == nil {
				t.Fatal("a wrong PUK was taken")
			}
		}, inGo: func(ctx context.Context, c CardSetup) error { return c.CheckPuk(ctx, []byte(factoryPUK), false) },
			call: func(r running) error { return r.checkPuk(factoryPUK, false) }, sends: 0x24, parts: []cardv1alpha1.CardPart{partPUKTries}},
		// The wrong PINs that block the card here are refused changes, and those wipe the held PIN.
		{name: "UnblockPin", noPIN: true, inGo: func(ctx context.Context, c CardSetup) error {
			return c.UnblockPin(ctx, []byte(factoryPUK), []byte(testPIN), false)
		},
			ready: func(t *testing.T, _ *world, _ *fakeCard, r running) {
				t.Helper()
				for range 3 {
					if r.changePin("wrong-0", testPIN, true) == nil {
						t.Fatal("a wrong PIN was taken")
					}
				}
			}, call: func(r running) error { return r.unblockPin(factoryPUK, testPIN, false) }, sends: 0x2C,
			parts: []cardv1alpha1.CardPart{partPIN, partPINTries, partPUKTries}},
		{name: "SetManagementKey", inGo: func(ctx context.Context, c CardSetup) error {
			return c.SetManagementKey(ctx, factoryManagementKey, hostKey)
		},
			call: func(r running) error { return r.setManagementKey(factoryManagementKey, hostKey) }, sends: 0xFF,
			parts: []cardv1alpha1.CardPart{partManagement}},
		{name: "MakeKey", inGo: func(ctx context.Context, c CardSetup) error { _, err := c.MakeKey(ctx, "root", hostKey); return err },
			options: touchKey, touches: 1, call: func(r running) error { _, err := r.makeKey("root", hostKey); return err }, sends: 0x47,
			parts: []cardv1alpha1.CardPart{partKey}},
		{name: "DeleteKey", inGo: func(ctx context.Context, c CardSetup) error { return c.DeleteKey(ctx, "9c", spki, hostKey) },
			options: touchKey, ready: root, touches: 1, call: func(r running) error { return r.deleteKey("9c", spki, hostKey) },
			sends: 0xF6, parts: []cardv1alpha1.CardPart{partKey}},
		{name: "WriteCertificate", inGo: func(ctx context.Context, c CardSetup) error {
			return c.WriteCertificate(ctx, CardCertificateWrite{Slot: "9c", Certificate: placeholder}, hostKey)
		},
			options: touchKey, touches: 1, call: write(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Certificate: placeholder}),
			sends: 0xDB, parts: []cardv1alpha1.CardPart{partCertificate}},
		{name: "WriteCertificate, remove", inGo: func(ctx context.Context, c CardSetup) error {
			return c.WriteCertificate(ctx, CardCertificateWrite{Slot: "9c", Remove: true}, hostKey)
		},
			options: touchKey, ready: func(t *testing.T, _ *world, c *fakeCard, _ running) {
				t.Helper()
				c.card.PutObject(pivtest.ObjectSlot9C, pivtest.CertificateObject(placeholder))
			}, touches: 1, call: write(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Remove: true}),
			sends: 0xDB, parts: []cardv1alpha1.CardPart{partCertificate}},
	}
}

// snapshot is the state of the card as the calls that change nothing tell it.
func snapshot(t *testing.T, r running) string {
	t.Helper()
	d := r.describe(t)
	for _, s := range d.GetSlots() {
		s.Served = false // of the driver, not of the card
	}
	cert, _ := r.readCertificate("9c")
	return prototext.MarshalOptions{}.Format(d) + hex.EncodeToString(cert)
}

// The card is pulled out before and after every APDU of every call that changes it. For each: the refusal says "not sent" and the card
// is as before; or "unknown" with the parts, and the card is as before or as after, which Describe and ReadCertificate then tell; or the call
// is a success, or "answered", and the card is as after. The command is sent once at most, the PIN that the driver held is wiped, and
// the next call finds the card again.
func TestTheCardIsPulledOutAtEveryAPDUOfEveryChangingCall(t *testing.T) {
	for _, call := range changingCalls() {
		t.Run(call.name, func(t *testing.T) {
			setup := func(t *testing.T) (*world, *fakeCard, running) {
				t.Helper()
				w := newWorld(t)
				w.bus.cut = &cutter{}
				c := w.addCard(call.options, attestAs{})
				r := w.run(cardOptions())
				if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
					t.Fatal(err)
				}
				if call.ready != nil {
					call.ready(t, w, c, r)
				}
				if r.status(t).GetLocked() != call.noPIN {
					t.Fatalf("before the call the driver is locked: %t", !call.noPIN)
				}
				return w, c, r
			}
			touch := func(c *fakeCard) {
				for range call.touches {
					c.card.Touch(time.Second)
				}
			}
			w, c, r := setup(t)
			before := snapshot(t, r)
			w.bus.cut.arm(-1, false)
			touch(c)
			if err := call.call(r); err != nil {
				t.Fatalf("with no pull: %v", err)
			}
			seen, _ := w.bus.cut.disarm()
			after := snapshot(t, r)
			if before == after {
				t.Fatal("the call changed nothing that can be read back")
			}
			last := bytes.LastIndexByte(seen, call.sends) // the last part of a command in parts
			if last < 0 {
				t.Fatalf("INS %02X was not sent: %X", call.sends, seen)
			}
			outcomes := map[cardv1alpha1.CardChange]int{}
			for at := range seen {
				for _, late := range []bool{false, true} {
					what := fmt.Sprintf("a pull at APDU %d of %d (INS %02X), carried out %t", at, len(seen), seen[at], late)
					w, c, r := setup(t)
					if got := snapshot(t, r); got != before {
						t.Fatalf("%s: another state to start from", what)
					}
					sent := countINS(c.card, call.sends)
					w.bus.cut.arm(at, late)
					touch(c)
					err := call.call(r)
					if _, pulled := w.bus.cut.disarm(); !pulled {
						t.Fatalf("%s: the card was not pulled out", what)
					}
					if !r.status(t).GetLocked() {
						t.Errorf("%s: a PIN is held", what)
					}
					now := snapshot(t, r)
					out := outcomeOf(err)
					if err != nil {
						outcomes[out.GetChange()]++
					}
					switch {
					case at < last:
						// Also a part of a command in parts: the card runs nothing before the last.
						if err == nil || out.GetChange() != sentNothing || len(out.GetParts()) != 0 || now != before {
							t.Errorf("%s: %v, outcome %v, changed %t", what, err, out, now != before)
						}
					case at == last:
						wantOutcome(t, what, err, connect.CodeUnavailable, reasonCard, isUnknown, call.parts...)
						if want := map[bool]string{false: before, true: after}[late]; now != want {
							t.Errorf("%s: the card is not as the pull left it", what)
						}
					default:
						if err != nil {
							wantOutcome(t, what, err, connect.CodeUnavailable, reasonCard, wasAnswered, partKey)
							if call.name != "MakeKey" {
								t.Errorf("%s: %v", what, err)
							}
						}
						if now != after {
							t.Errorf("%s: the card is not as after the call", what)
						}
					}
					parts := bytes.Count(seen, []byte{call.sends})
					if n := countINS(c.card, call.sends) - sent; n > parts {
						t.Errorf("%s: INS %02X was sent %d times", what, call.sends, n)
					}
					pivtest.RequireNoForbidden(t, c.card)
				}
			}
			t.Logf("%d APDUs, outcomes %v", len(seen), outcomes)
		})
	}
}

// Set-up from a new card to the state of a root key, and back, leaves none of the forbidden commands on the card: no reset, no retry
// counters, no import, nothing written to slot f9 or to an object that is not the certificate of a key slot, no other application, and
// no management key of another kind than AES-192 with a touch.
func TestNoCallSendsAForbiddenCommand(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	var sets []byte
	o := cardOptions()
	r := w.run(o)
	steps := []func() error{
		func() error { return r.changePuk(factoryPUK, testPUK, false) },
		func() error { return r.changePin(factoryPIN, testPIN, false) },
		func() error { return r.setManagementKey(factoryManagementKey, hostKey) },
		func() error { _, err := r.makeKey("root", hostKey); return err },
		func() error {
			return r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Certificate: placeholder, ManagementKey: bytes.Clone(hostKey)})
		},
		func() error { _, err := r.checkManagementKey(hostKey); return err },
		func() error {
			return r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Remove: true, ManagementKey: bytes.Clone(hostKey)})
		},
		func() error { return r.deleteKey("9c", slotState(t, r.describe(t), "9c").GetSpkiDer(), hostKey) },
	}
	for i, step := range steps {
		if i >= 3 {
			c.card.Touch(time.Second)
		}
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	pivtest.RequireNoForbidden(t, c.card)
	allowed := []byte{0xA4, 0xFD, 0xF8, 0x20, 0x24, 0x2C, 0xF7, 0xCB, 0xDB, 0xC0, 0x87, 0x47, 0xF9, 0xFF, 0xF6}
	for _, e := range c.card.Log() {
		if !slices.Contains(allowed, e.INS) {
			t.Errorf("INS %02X was sent", e.INS)
		}
		if e.INS == 0xFF {
			sets = append(sets, e.P2)
		}
	}
	if !bytes.Equal(sets, []byte{0xFE}) {
		t.Errorf("SET MANAGEMENT KEY with P2 %X, want FE once", sets)
	}
}

// No PIN, PUK or management key reaches the journal, an error, a detail of one, or a formatted value of the driver, in any of the forms a
// value takes there: with calls that succeed, that are refused, and that lose the card in the middle.
func TestNoSecretReachesTheJournalOrAnError(t *testing.T) {
	var journal bytes.Buffer
	secrets := map[string][]byte{"the PIN": []byte(testPIN), "the new PIN": []byte("5503-new"), "the PUK": []byte(testPUK), "the new PUK": []byte("9917-new"),
		"the management key": hostKey, "the new management key": otherKey, "a wrong PIN": []byte("4420-bad"), "a wrong key": []byte("a wrong management key!!")}
	var texts []string
	note := func(err error) {
		if err == nil {
			return
		}
		texts = append(texts, err.Error(), fmt.Sprintf("%v %+v %#v", err, err, err))
		if out := outcomeOf(err); out != nil {
			texts = append(texts, fmt.Sprintf("%v %+v", out, out))
		}
	}
	for at := -1; at < 12; at++ {
		w := newWorld(t)
		w.bus.cut = &cutter{}
		c := w.addCard(pivtest.Options{PIN: testPIN, PUK: testPUK, ManagementKey: hostKey}, attestAs{})
		o := cardOptions()
		o.Logger = slog.New(slog.NewTextHandler(&journal, &slog.HandlerOptions{Level: slog.LevelDebug}))
		r := w.run(o)
		c.card.Touch(0)
		note(r.doUnlock(testPIN, holdSession))
		for _, call := range []func() error{
			func() error { return r.changePin("4420-bad", "5503-new", false) },
			func() error { return r.changePin(testPIN, "5503-new", false) },
			func() error { return r.changePuk(testPUK, "9917-new", false) },
			func() error { return r.unblockPin("9917-new", testPIN, false) },
			func() error { return r.setManagementKey(secrets["a wrong key"], otherKey) },
			func() error { return r.setManagementKey(hostKey, otherKey) },
			func() error { _, err := r.checkManagementKey(hostKey); return err },
			func() error { _, err := r.makeKey("root", secrets["a wrong key"]); return err },
			func() error { return r.deleteKey("9c", []byte{1}, otherKey) },
			func() error {
				return r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Certificate: placeholder, ManagementKey: bytes.Clone(otherKey)})
			},
		} {
			w.bus.cut.arm(at, true)
			note(call())
			w.bus.cut.disarm()
			texts = append(texts, fmt.Sprintf("%+v %#v", r.s, r.s.sess), fmt.Sprintf("%v", &r.s.pin))
		}
	}
	texts = append(texts, journal.String())
	if len(texts) < 100 || !strings.Contains(journal.String(), "method=SetManagementKey") {
		t.Fatalf("%d texts and a journal of %d octets: the calls did not run", len(texts), journal.Len())
	}
	all := strings.ToLower(strings.Join(texts, "\n"))
	for name, secret := range secrets {
		for _, form := range []string{string(secret), hex.EncodeToString(secret), strings.Trim(fmt.Sprintf("%d", secret), "[]"), fmt.Sprintf("%#v", secret),
			strings.ReplaceAll(strings.Trim(fmt.Sprintf("%d", secret), "[]"), " ", ", ")} {
			if strings.Contains(all, strings.ToLower(form)) {
				t.Errorf("%s is in a text", name)
			}
		}
	}
}

// The slices of a request are cleared when the call returns, whether it was refused by the rule, by its shape, or ran.
func TestTheSecretsOfARequestAreClearedAndTheirMemoryIsGivenBack(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	refuse := false
	o := cardOptions()
	o.Card.Allow = func(context.Context, CardCall) error {
		if refuse {
			return ErrCardOff
		}
		return nil
	}
	r := w.run(o)
	svc, ctx := cardService{s: r.s}, context.Background()
	for _, refuse = range []bool{true, false} {
		for _, wrong := range []string{"", "-and-too-long"} {
			pin, next := []byte("wrong-1"), []byte(testPIN+wrong)
			_, _ = svc.ChangePin(ctx, connect.NewRequest(&cardv1alpha1.ChangePinRequest{CurrentPin: pin, NewPin: next}))
			puk, nextPuk := []byte("wrong-1"), []byte(testPUK+wrong)
			_, _ = svc.ChangePuk(ctx, connect.NewRequest(&cardv1alpha1.ChangePukRequest{CurrentPuk: puk, NewPuk: nextPuk}))
			puk2, pin2 := []byte("wrong-1"), []byte(testPIN+wrong)
			_, _ = svc.UnblockPin(ctx, connect.NewRequest(&cardv1alpha1.UnblockPinRequest{Puk: puk2, NewPin: pin2}))
			k := func() []byte { return append(bytes.Clone(hostKey), wrong...) }
			k1, k2, k3, k4, k5, k6 := k(), k(), k(), k(), k(), k()
			_, _ = svc.SetManagementKey(ctx, connect.NewRequest(&cardv1alpha1.SetManagementKeyRequest{CurrentKey: k1, NewKey: k2}))
			_, _ = svc.CheckManagementKey(ctx, connect.NewRequest(&cardv1alpha1.CheckManagementKeyRequest{Key: k3}))
			_, _ = svc.MakeKey(ctx, connect.NewRequest(&cardv1alpha1.MakeKeyRequest{Purpose: "root", ManagementKey: k4}))
			_, _ = svc.DeleteKey(ctx, connect.NewRequest(&cardv1alpha1.DeleteKeyRequest{Slot: "9c", ExpectedSpkiDer: []byte{1}, ManagementKey: k5}))
			_, _ = svc.WriteCertificate(ctx, connect.NewRequest(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Certificate: []byte{1}, ManagementKey: k6}))
			for i, b := range [][]byte{pin, next, puk, nextPuk, puk2, pin2, k1, k2, k3, k4, k5, k6} {
				if !bytes.Equal(b, make([]byte, len(b))) {
					t.Errorf("refused by the rule %t, too long %t: secret %d was not cleared", refuse, wrong != "", i)
				}
			}
		}
	}
	held, free, cerr := cardCalls{s: r.s, ofRequest: true}.hold(ctx, "ChangePin", []byte("abcdef"), []byte("ghijkl"))
	if cerr != nil {
		t.Fatal(cerr)
	}
	free()
	for _, m := range held {
		if m.held() || m.view() != nil || m.page != nil {
			t.Error("a secret is held after the call")
		}
	}
}
