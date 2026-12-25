package yubikey

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/usbccidtest"
)

const (
	yes    = cardv1alpha1.Answer_ANSWER_YES
	no     = cardv1alpha1.Answer_ANSWER_NO
	silent = cardv1alpha1.Answer_ANSWER_NOT_REPORTED
)

// The service is off unless the host turns it on, and it does not start without a rule.
func TestTheCardServiceIsOffByDefaultAndNeedsARule(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	o := cardOptions()
	o.Card = nil
	s, err := w.start(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CardHandler(); !errors.Is(err, ErrCardOff) {
		t.Errorf("CardHandler of a driver with the service off: %v", err)
	}
	_ = s.Close()
	o.Card = &CardOptions{}
	if _, err := w.start(o); !errors.Is(err, ErrCardRule) {
		t.Errorf("no rule: %v", err)
	}
}

// The host's rule is asked for every verb, first, with what the call names, and a refusal reaches neither the card nor the caller's text.
func TestTheHostsRuleDecidesEveryVerb(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	var asked []CardCall
	o := cardOptions()
	o.Card.Allow = func(_ context.Context, call CardCall) error {
		asked = append(asked, call)
		return errors.New("a text of the host's")
	}
	r := w.run(o)
	before := len(c.card.Log())
	calls := []func() error{
		func() error {
			_, err := r.card.Describe(context.Background(), connect.NewRequest(&cardv1alpha1.DescribeRequest{}))
			return err
		},
		func() error { return r.changePin(factoryPIN, testPIN, true) },
		func() error { return r.changePuk(factoryPUK, testPUK, false) },
		func() error { return r.checkPuk(testPUK, true) },
		func() error { return r.unblockPin(factoryPUK, testPIN, false) },
		func() error { return r.setManagementKey(factoryManagementKey, hostKey) },
		func() error { _, err := r.checkManagementKey(hostKey); return err },
		func() error { _, err := r.makeKey("root", hostKey); return err },
		func() error { return r.deleteKey("9c", []byte{1}, hostKey) },
		func() error { return r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "9d"}) },
		func() error { _, err := r.readCertificate("9c"); return err },
		func() error { _, err := r.unaccepted("9c"); return err },
	}
	want := []CardCall{{Verb: "Describe"}, {Verb: "ChangePin", LastTry: true}, {Verb: "ChangePuk"}, {Verb: "CheckPuk", LastTry: true}, {Verb: "UnblockPin"}, {Verb: "SetManagementKey"},
		{Verb: "CheckManagementKey"}, {Verb: "MakeKey", Purpose: "root"}, {Verb: "DeleteKey", Slot: "9c"}, {Verb: "WriteCertificate", Slot: "9d"},
		{Verb: "ReadCertificate", Slot: "9c"}, {Verb: "ReadUnacceptedAttestation", Slot: "9c"}}
	for i, call := range calls {
		err := call()
		if len(asked) != i+1 {
			t.Fatalf("%s: asked %d times: %v", want[i].Verb, len(asked), asked)
		}
		wantOutcome(t, want[i].Verb, err, connect.CodePermissionDenied, reasonCaller, sentNothing)
		if strings.Contains(err.Error(), "text") {
			t.Errorf("%s: the text of the rule reached the caller", want[i].Verb)
		}
		if asked[i] != want[i] {
			t.Errorf("asked %+v, want %+v", asked[i], want[i])
		}
	}
	if n := len(c.card.Log()); n != before {
		t.Errorf("%d commands reached the card", n-before)
	}
	methods := cardv1alpha1.File_atoom_key_card_v1alpha1_card_proto.Services().ByName("CardService").Methods()
	if methods.Len() != len(want) {
		t.Errorf("the service has %d methods and this test asks for %d", methods.Len(), len(want))
	}
}

// Describe of a card in factory state, and of one that was set up; it changes nothing and spends no try.
func TestDescribe(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	d := r.describe(t)
	if d.GetSerial() != pivtest.DefaultSerial || d.GetFirmware() != "5.8.0" {
		t.Errorf("serial %d, firmware %s", d.GetSerial(), d.GetFirmware())
	}
	for what, s := range map[string]*cardv1alpha1.SecretState{"PIN": d.GetPin(), "PUK": d.GetPuk()} {
		if s.GetFactory() != yes || s.TriesLeft == nil || s.GetTriesLeft() != 3 || s.GetTriesTotal() != 3 {
			t.Errorf("%s: %v", what, s)
		}
	}
	if m := d.GetManagementKey(); m.GetFactory() != yes || m.GetTouch() != no || m.GetAlgorithm() != "AES-192" {
		t.Errorf("management key: %v", m)
	}
	if len(d.GetSlots()) != 24 {
		t.Fatalf("%d slots", len(d.GetSlots()))
	}
	for _, s := range d.GetSlots() {
		if s.GetKey() != no || s.GetAlgorithm() != "" || s.GetServed() || (s.GetPurpose() != "") != (s.GetSlot() == "9c") {
			t.Errorf("slot %v", s)
		}
	}
	for _, step := range []error{r.changePin(factoryPIN, testPIN, false), r.changePuk(factoryPUK, testPUK, false), r.setManagementKey(factoryManagementKey, hostKey)} {
		if step != nil {
			t.Fatal(step)
		}
	}
	c.card.Touch(time.Second)
	k, err := r.makeKey("root", hostKey)
	if err != nil {
		t.Fatal(err)
	}
	d = r.describe(t)
	if d.GetPin().GetFactory() != no || d.GetPuk().GetFactory() != no || d.GetManagementKey().GetFactory() != no || d.GetManagementKey().GetTouch() != yes {
		t.Errorf("after the set-up: %v %v %v", d.GetPin(), d.GetPuk(), d.GetManagementKey())
	}
	s := slotState(t, d, "9c")
	if s.GetKey() != yes || s.GetAlgorithm() != "P-384" || s.GetPinPolicy() != "always" || s.GetTouchPolicy() != "always" || s.GetOrigin() != "generated" ||
		s.GetPurpose() != "root" || !s.GetServed() || !bytes.Equal(s.GetSpkiDer(), k.GetSpkiDer()) {
		t.Errorf("slot 9c: %v", s)
	}
	pivtest.RequireNoForbidden(t, c.card)
}

// What the card does not tell is "not reported", and not a value; the tries of the PIN come from the empty VERIFY then.
func TestDescribeSaysNotReported(t *testing.T) {
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{}, 0xF7, 0x6D00, false)
	r := w.run(cardOptions())
	wc.on = true
	d := r.describe(t)
	if p := d.GetPin(); p.GetFactory() != silent || p.TriesLeft == nil || p.GetTriesLeft() != 3 || p.TriesTotal != nil {
		t.Errorf("PIN: %v", p)
	}
	if p := d.GetPuk(); p.GetFactory() != silent || p.TriesLeft != nil || p.TriesTotal != nil {
		t.Errorf("PUK: %v", p)
	}
	if m := d.GetManagementKey(); m.GetFactory() != silent || m.GetTouch() != silent || m.GetAlgorithm() != "not_reported" {
		t.Errorf("management key: %v", m)
	}
	for _, s := range d.GetSlots() {
		if s.GetKey() != silent {
			t.Errorf("slot: %v", s)
		}
	}
}

// ChangePin and ChangePuk from every state: factory and known values, a wrong one, the last try, a blocked one; one command a call.
func TestChangePinAndPuk(t *testing.T) {
	type value struct {
		name, wrong, blocked, last string
		change                     func(r running, current, next string, last bool) error
		factory, next, third       string
		tries                      cardv1alpha1.CardPart
		state                      func(*cardv1alpha1.DescribeResponse) *cardv1alpha1.SecretState
	}
	for _, v := range []value{
		{"PIN", reasonPIN, reasonBlocked, reasonRetries, running.changePin, factoryPIN, testPIN, "other-1", partPINTries, (*cardv1alpha1.DescribeResponse).GetPin},
		{"PUK", reasonPUK, reasonPUKBlocked, reasonPUKRetries, running.changePuk, factoryPUK, testPUK, "other-2", partPUKTries, (*cardv1alpha1.DescribeResponse).GetPuk},
	} {
		w := newWorld(t)
		c := w.addCard(pivtest.Options{}, attestAs{})
		r := w.run(cardOptions())
		if err := v.change(r, v.factory, v.next, false); err != nil {
			t.Fatalf("%s: factory to new: %v", v.name, err)
		}
		if err := v.change(r, v.next, v.third, false); err != nil {
			t.Fatalf("%s: known to new: %v", v.name, err)
		}
		if n := countINS(c.card, 0x24); n != 2 {
			t.Errorf("%s: %d commands for two calls", v.name, n)
		}
		out := wantOutcome(t, v.name+": a wrong value", v.change(r, "wrong-1", v.next, false), connect.CodePermissionDenied, v.wrong, wasAnswered, v.tries)
		if out.TriesLeft == nil || out.GetTriesLeft() != 2 {
			t.Errorf("%s: %v", v.name, out)
		}
		wantOutcome(t, v.name+": a wrong value", v.change(r, "wrong-2", v.next, false), connect.CodePermissionDenied, v.wrong, wasAnswered, v.tries)
		// The last try is kept, unless the caller names it.
		wantOutcome(t, v.name+": the last try", v.change(r, v.third, v.next, false), connect.CodeFailedPrecondition, v.last, sentNothing)
		if n := v.state(r.describe(t)).GetTriesLeft(); n != 1 {
			t.Fatalf("%s: %d tries left, want 1", v.name, n)
		}
		if err := v.change(r, v.third, v.next, true); err != nil {
			t.Fatalf("%s: the last try, allowed: %v", v.name, err)
		}
		if n := v.state(r.describe(t)).GetTriesLeft(); n != 3 {
			t.Errorf("%s: %d tries left after a change", v.name, n)
		}
		for range 2 {
			wantOutcome(t, v.name+": a wrong value", v.change(r, "wrong-3", v.third, false), connect.CodePermissionDenied, v.wrong, wasAnswered, v.tries)
		}
		out = wantOutcome(t, v.name+": a wrong last try", v.change(r, "wrong-4", v.third, true), connect.CodeFailedPrecondition, v.blocked, wasAnswered, v.tries)
		if out.TriesLeft == nil || out.GetTriesLeft() != 0 {
			t.Errorf("%s: %v", v.name, out)
		}
		sent := countINS(c.card, 0x24)
		wantOutcome(t, v.name+": blocked", v.change(r, v.next, v.third, true), connect.CodeFailedPrecondition, v.blocked, sentNothing)
		if countINS(c.card, 0x24) != sent {
			t.Errorf("%s: a blocked value was sent", v.name)
		}
		pivtest.RequireNoForbidden(t, c.card)
	}
}

// A new value is 6 to 8 printable ASCII characters, not the current and not the factory one; a current one is what can be on a card.
func TestANewPINOrPUKIsHeldToItsRulesBeforeTheCardIsAsked(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	before := len(c.card.Log())
	for _, next := range []string{"", "12345", "123456789", factoryPIN, testPIN, "abc\x1fdef", "abcdef\xff", "abc\x7fdef"} {
		wantOutcome(t, "ChangePin", r.changePin(testPIN, next, false), connect.CodeInvalidArgument, reasonValue, sentNothing)
	}
	for _, next := range []string{"", "12345", factoryPUK, testPUK} {
		wantOutcome(t, "ChangePuk", r.changePuk(testPUK, next, false), connect.CodeInvalidArgument, reasonValue, sentNothing)
	}
	wantOutcome(t, "UnblockPin", r.unblockPin(testPUK, factoryPIN, false), connect.CodeInvalidArgument, reasonValue, sentNothing)
	for _, current := range []string{"", "12345", "123456789", "123456\xff"} {
		wantOutcome(t, "ChangePin", r.changePin(current, testPIN, false), connect.CodeInvalidArgument, reasonPIN, sentNothing)
		wantOutcome(t, "ChangePuk", r.changePuk(current, testPUK, false), connect.CodeInvalidArgument, reasonPUK, sentNothing)
	}
	for _, next := range [][]byte{nil, hostKey[:16], append(bytes.Clone(hostKey), 1), factoryManagementKey, bytes.Repeat([]byte{7}, 24), otherKey} {
		wantOutcome(t, "SetManagementKey", r.setManagementKey(otherKey, next), connect.CodeInvalidArgument, reasonValue, sentNothing)
	}
	wantOutcome(t, "SetManagementKey", r.setManagementKey(otherKey[:23], hostKey), connect.CodeInvalidArgument, reasonManagementKey, sentNothing)
	if n := len(c.card.Log()); n != before {
		t.Errorf("%d commands reached the card", n-before)
	}
}

// A card that refuses a new value by a rule of its own (6985, or 6A80) says so, and the outcome says whether a try went.
func TestANewValueThatTheCardDoesNotTake(t *testing.T) {
	for _, sw := range []uint16{0x6985, 0x6A80} {
		w := newWorld(t)
		_, wc := w.addWordCard(pivtest.Options{}, 0x24, sw, false)
		r := w.run(cardOptions())
		wc.on = true
		out := wantOutcome(t, "ChangePin", r.changePin(factoryPIN, testPIN, false), connect.CodeFailedPrecondition, reasonValue, wasAnswered)
		if out.TriesLeft == nil || out.GetTriesLeft() != 3 {
			t.Errorf("%04X: %v", sw, out)
		}
	}
}

// A changed PIN locks the driver, as a refused change does, and the key port goes on after the next Unlock.
func TestTheKeyPortAndTheCardServiceShareOneSession(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	o := cardOptions()
	o.Purposes = []purpose.Declaration{decl("a", ES384, "9a", "once", "never")}
	r := w.run(o)
	if _, err := r.makeKey("a", factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.sign("a", ES384); err != nil {
		t.Fatalf("the key port serves the key at once: %v", err)
	}
	// A call that authenticates the card anew ends the verification; the held PIN brings it back.
	if _, err := r.checkManagementKey(factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	if err := r.sign("a", ES384); err != nil {
		t.Fatalf("after CheckManagementKey: %v", err)
	}
	wantOutcome(t, "a wrong PIN", r.changePin("000000", testPIN, false), connect.CodePermissionDenied, reasonPIN, wasAnswered, partPINTries)
	wantRefusal(t, "sign after a refused change", r.sign("a", ES384), connect.CodeFailedPrecondition, reasonLocked)
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.changePin(factoryPIN, testPIN, false); err != nil {
		t.Fatal(err)
	}
	if !r.status(t).GetLocked() {
		t.Error("the driver holds a PIN that is no longer the card's")
	}
	wantRefusal(t, "sign after the change", r.sign("a", ES384), connect.CodeFailedPrecondition, reasonLocked)
	if err := r.doUnlock(testPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	if err := r.sign("a", ES384); err != nil {
		t.Fatal(err)
	}
	if n := c.dev.ClaimAttempts(); n != 1 {
		t.Errorf("%d claims, want one session", n)
	}
}

// Nothing that a call authenticated outlives it: a command that needs the management key is refused by the card right after.
func TestTheManagementKeyIsNotAuthenticatedAfterACall(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	if res, err := r.checkManagementKey(factoryManagementKey); err != nil || res.GetResult() != cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT {
		t.Fatalf("%v %v", res, err)
	}
	if err := r.s.sess.card.SetManagementKey(hostKey, time.Second); err == nil || !strings.Contains(err.Error(), "6982") {
		t.Fatalf("SET MANAGEMENT KEY after the call: %v", err)
	}
}

// UnblockPin: a blocked PIN gets a new value and full tries. A PIN that is not blocked, a wrong PUK, the last try and a blocked PUK are
// refused.
func TestUnblockPin(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	wantOutcome(t, "a PIN that is not blocked", r.unblockPin(factoryPUK, testPIN, false), connect.CodeFailedPrecondition, reasonNotBlocked, sentNothing)
	block := func() {
		t.Helper()
		for i := range 3 {
			if err := r.changePin("wrong-0", "abcdef", i == 2); err == nil {
				t.Fatal("a wrong PIN was taken")
			}
		}
	}
	block()
	if n := r.describe(t).GetPin().GetTriesLeft(); n != 0 {
		t.Fatalf("%d tries left, want a blocked PIN", n)
	}
	if err := r.unblockPin(factoryPUK, testPIN, false); err != nil {
		t.Fatal(err)
	}
	if p := r.describe(t).GetPin(); p.GetTriesLeft() != 3 || p.GetFactory() != no {
		t.Errorf("after UnblockPin: %v", p)
	}
	if err := r.doUnlock(testPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	block()
	out := wantOutcome(t, "a wrong PUK", r.unblockPin("wrong-1", "new-pin", false), connect.CodePermissionDenied, reasonPUK, wasAnswered, partPUKTries)
	if out.GetTriesLeft() != 2 {
		t.Errorf("%v", out)
	}
	wantOutcome(t, "a wrong PUK", r.unblockPin("wrong-1", "new-pin", false), connect.CodePermissionDenied, reasonPUK, wasAnswered, partPUKTries)
	wantOutcome(t, "the last try", r.unblockPin(factoryPUK, "new-pin", false), connect.CodeFailedPrecondition, reasonPUKRetries, sentNothing)
	wantOutcome(t, "a wrong last try", r.unblockPin("wrong-1", "new-pin", true), connect.CodeFailedPrecondition, reasonPUKBlocked, wasAnswered, partPUKTries)
	sent := countINS(c.card, 0x2C)
	wantOutcome(t, "a blocked PUK", r.unblockPin(factoryPUK, "new-pin", true), connect.CodeFailedPrecondition, reasonPUKBlocked, sentNothing)
	if countINS(c.card, 0x2C) != sent {
		t.Error("a blocked PUK was sent")
	}
	pivtest.RequireNoForbidden(t, c.card)
}

// The management key: set, checked, wrong, with and without a touch. The card keeps no counter for it, and Describe shows the new state.
func TestTheManagementKey(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	check := func(what string, key []byte, want cardv1alpha1.ManagementKeyCheck, waited int32) {
		t.Helper()
		res, err := r.checkManagementKey(key)
		if err != nil || res.GetResult() != want || res.GetWaitedMs() < waited || res.GetWaitedMs() > waited+100 {
			t.Fatalf("%s: %v %v", what, res, err)
		}
	}
	check("the factory key", factoryManagementKey, cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT, 0)
	check("a wrong key", hostKey, cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG, 0)
	out := wantOutcome(t, "SetManagementKey with a wrong key", r.setManagementKey(otherKey, hostKey), connect.CodePermissionDenied, reasonManagementKey, sentNothing)
	if out.WaitedMs == nil {
		t.Errorf("%v", out)
	}
	if err := r.setManagementKey(factoryManagementKey, hostKey); err != nil {
		t.Fatal(err)
	}
	if m := r.describe(t).GetManagementKey(); m.GetFactory() != no || m.GetTouch() != yes || m.GetAlgorithm() != "AES-192" {
		t.Errorf("after SetManagementKey: %v", m)
	}
	c.card.Touch(2 * time.Second)
	check("the host's key, touched", hostKey, cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT, 2000)
	c.card.Touch(2 * time.Second)
	check("the factory key, touched", factoryManagementKey, cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG_OR_NOT_TOUCHED, 2000)
	check("the host's key, not touched", hostKey, cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG_OR_NOT_TOUCHED, 15000)
	_, err := r.makeKey("root", hostKey) // nobody touches the card
	out = wantOutcome(t, "MakeKey with no touch", err, connect.CodeFailedPrecondition, reasonManagementOrTouch, sentNothing)
	if out.GetWaitedMs() < 15000 {
		t.Errorf("%v", out)
	}
	c.card.Touch(time.Second)
	if err := r.setManagementKey(hostKey, otherKey); err != nil {
		t.Fatalf("known to new: %v", err)
	}
	c.card.Touch(time.Second)
	check("the second key", otherKey, cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT, 1000)
	if n := countINS(c.card, 0xFF); n != 2 {
		t.Errorf("%d SET MANAGEMENT KEY for two changes", n)
	}
	pivtest.RequireNoForbidden(t, c.card)
}

// A management key that is not AES-192 is refused before anything is sent.
func TestAManagementKeyOfAnotherTypeIsRefused(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{ManagementKey: bytes.Repeat([]byte{3, 4}, 16), ManagementKeyAlgorithm: pivtest.AlgAES256}, attestAs{})
	r := w.run(cardOptions())
	_, err := r.checkManagementKey(hostKey)
	wantOutcome(t, "CheckManagementKey", err, connect.CodeFailedPrecondition, reasonManagementType, sentNothing)
	wantOutcome(t, "SetManagementKey", r.setManagementKey(otherKey, hostKey), connect.CodeFailedPrecondition, reasonManagementType, sentNothing)
	if m := r.describe(t).GetManagementKey(); m.GetAlgorithm() != "AES-256" {
		t.Errorf("%v", m)
	}
	if countINS(c.card, 0x87) != 0 {
		t.Error("an authentication was sent")
	}
}

// MakeKey makes the key of a declared purpose in an empty slot, and in no other. The key port serves it, and its attestation, with the
// card's own certificate, also from a later instance of the driver.
func TestMakeKeyAndItsAttestationInALaterSession(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{ManagementKey: hostKey, ManagementKeyTouch: true}, attestAs{})
	r := w.run(cardOptions())
	c.card.Touch(time.Second)
	k, err := r.makeKey("root", hostKey)
	if err != nil {
		t.Fatal(err)
	}
	if k.GetSlot() != "9c" || k.GetPinPolicy() != "always" || k.GetTouchPolicy() != "always" || !strings.HasPrefix(k.GetKeyId(), "9c") {
		t.Errorf("%v", k)
	}
	pub, err := r.key.PublicKey(context.Background(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "root"}))
	if err != nil || !bytes.Equal(pub.Msg.GetSpkiDer(), k.GetSpkiDer()) || pub.Msg.GetKeyId() != k.GetKeyId() {
		t.Fatalf("PublicKey: %v %v", pub, err)
	}
	generated := countINS(c.card, 0x47)
	_, err = r.makeKey("root", hostKey)
	wantOutcome(t, "a slot that holds the key", err, connect.CodeAlreadyExists, reasonOccupied, sentNothing)
	_, err = r.makeKey("other", hostKey)
	wantOutcome(t, "a purpose that is not declared", err, connect.CodeInvalidArgument, reasonPurpose, sentNothing)
	_, err = r.makeKey("root", hostKey[:16])
	wantOutcome(t, "a short management key", err, connect.CodeInvalidArgument, reasonManagementKey, sentNothing)
	if countINS(c.card, 0x47) != generated {
		t.Error("a key was generated")
	}
	_ = r.s.Close()

	o := cardOptions()
	o.Card = nil // a driver of another process, with the card service off
	later := w.run(o)
	at, err := later.key.Attest(context.Background(), connect.NewRequest(&keyv1alpha1.AttestRequest{Purpose: "root"}))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(at.Msg.GetAttestationSigner(), w.pki.F9.Raw) {
		t.Error("the signer is not the certificate of slot f9")
	}
	ev, err := w.ver.VerifyDER(at.Msg.GetAttestation(), at.Msg.GetAttestationSigner())
	if err != nil || !ev.Generated || ev.Slot != 0x9C || ev.Serial != pivtest.DefaultSerial {
		t.Fatalf("the chain to the root: %+v %v", ev, err)
	}
	v, err := later.key.VerifyAttestation(context.Background(), connect.NewRequest(&keyv1alpha1.VerifyAttestationRequest{
		Attestation: at.Msg.GetAttestation(), AttestationSigner: at.Msg.GetAttestationSigner()}))
	if err != nil || !bytes.Equal(v.Msg.GetSpkiDer(), k.GetSpkiDer()) {
		t.Fatalf("VerifyAttestation: %v %v", v, err)
	}
	pivtest.RequireNoForbidden(t, c.card)
}

// A slot is empty only when the card says so: every other word refuses MakeKey before the management key is used.
func TestMakeKeyNeedsTheCardToSayThatTheSlotIsEmpty(t *testing.T) {
	w := newWorld(t)
	fc, wc := w.addWordCard(pivtest.Options{}, 0xF7, 0x6982, false)
	r := w.run(cardOptions())
	wc.on = true
	_, err := r.makeKey("root", factoryManagementKey)
	wantOutcome(t, "an unclear slot", err, connect.CodeInternal, reasonStore, sentNothing)
	if countINS(fc.card, 0x47) != 0 || countINS(fc.card, 0x87) != 0 {
		t.Error("the card was used further")
	}
}

// A key whose attestation is not right is made and not served: the refusal says that the slot changed, and the host can delete it.
func TestAKeyThatIsNotAdoptedIsNamedAndCanBeDeleted(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{serial: 99})
	o := cardOptions()
	r := w.run(o)
	_, err := r.makeKey("root", factoryManagementKey)
	wantOutcome(t, "MakeKey", err, connect.CodeFailedPrecondition, reasonAttestation, wasAnswered, partKey)
	_ = r.s.Close()
	var p *Problems
	if _, err := w.start(o); !errors.As(err, &p) {
		t.Fatalf("a start with a refused key: %v", err)
	}
	o.Card.StartWithRefusedKeys = true
	r = w.run(o)
	s := slotState(t, r.describe(t), "9c")
	if s.GetKey() != yes || s.GetServed() {
		t.Fatalf("slot 9c: %v", s)
	}
	if err := r.deleteKey("9c", s.GetSpkiDer(), factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	if s := slotState(t, r.describe(t), "9c"); s.GetKey() != no {
		t.Errorf("slot 9c: %v", s)
	}
}

// DeleteKey deletes the key the caller names and no other.
func TestDeleteKey(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	k, err := r.makeKey("root", factoryManagementKey)
	if err != nil {
		t.Fatal(err)
	}
	spki := k.GetSpkiDer()
	for _, slot := range []string{"", "f9", "F9", "9C", "9b", "80", "81", "96", "09c", "9c "} {
		wantOutcome(t, "slot "+slot, r.deleteKey(slot, spki, factoryManagementKey), connect.CodeInvalidArgument, reasonSlot, sentNothing)
	}
	wantOutcome(t, "no expected key", r.deleteKey("9c", nil, factoryManagementKey), connect.CodeInvalidArgument, reasonExpectedKey, sentNothing)
	wantOutcome(t, "another key", r.deleteKey("9c", spki[1:], factoryManagementKey), connect.CodeFailedPrecondition, reasonExpectedKey, sentNothing)
	wantOutcome(t, "an empty slot", r.deleteKey("9a", spki, factoryManagementKey), connect.CodeNotFound, reasonAbsent, sentNothing)
	wantOutcome(t, "a wrong management key", r.deleteKey("9c", spki, hostKey), connect.CodePermissionDenied, reasonManagementKey, sentNothing)
	if countINS(c.card, 0xF6) != 0 {
		t.Fatal("DELETE KEY was sent")
	}
	if err := r.deleteKey("9c", spki, factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	if s := slotState(t, r.describe(t), "9c"); s.GetKey() != no || s.GetServed() {
		t.Errorf("slot 9c: %v", s)
	}
	_, err = r.key.PublicKey(context.Background(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "root"}))
	wantRefusal(t, "PublicKey of a deleted key", err, connect.CodeNotFound, reasonAbsent)
	if _, err := r.makeKey("root", factoryManagementKey); err != nil {
		t.Fatalf("the slot is free again: %v", err)
	}
	pivtest.RequireNoForbidden(t, c.card)
}

// A card that does not know DELETE KEY is older than firmware 5.7: the refusal says so. (Such a card is refused at the start as well.)
func TestDeleteKeyOnACardThatDoesNotKnowTheCommand(t *testing.T) {
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{}, 0xF6, 0x6D00, false)
	r := w.run(cardOptions())
	k, err := r.makeKey("root", factoryManagementKey)
	if err != nil {
		t.Fatal(err)
	}
	wc.on = true
	wantOutcome(t, "DeleteKey", r.deleteKey("9c", k.GetSpkiDer(), factoryManagementKey), connect.CodeFailedPrecondition, reasonFirmware, wasAnswered)
}

// The certificate object: the octets come back as they went in, whatever they are, in every slot and at every length that fits.
func TestTheCertificateObject(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	write := func(slot string, cert []byte, replace, remove bool) error {
		return r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: slot, Certificate: cert, Replace: replace, Remove: remove, ManagementKey: bytes.Clone(factoryManagementKey)})
	}
	for i, n := range []int{1, 2, 0x7F, 0x80, 0xFF, 0x100, 239, 240, 1000, 3054} {
		cert := bytes.Repeat([]byte{0x70, 0x00, 0xFE, 0x53, 0xFF}, n/5+1)[:n]
		slot := []string{"9a", "9c", "9d", "9e", "82", "83", "90", "94", "95", "87"}[i]
		_, err := r.readCertificate(slot)
		wantOutcome(t, "an empty slot", err, connect.CodeNotFound, reasonAbsent, sentNothing)
		if err := write(slot, cert, false, false); err != nil {
			t.Fatalf("%d octets: %v", n, err)
		}
		got, err := r.readCertificate(slot)
		if err != nil || !bytes.Equal(got, cert) {
			t.Fatalf("%d octets came back as %d: %v", n, len(got), err)
		}
	}
	wantOutcome(t, "3055 octets", write("9b", make([]byte, 3055), false, false), connect.CodeInvalidArgument, reasonSlot, sentNothing)
	wantOutcome(t, "3055 octets", write("9a", make([]byte, 3055), true, false), connect.CodeInvalidArgument, reasonCertificate, sentNothing)
	wantOutcome(t, "no octets", write("9a", nil, true, false), connect.CodeInvalidArgument, reasonCertificate, sentNothing)
	wantOutcome(t, "octets and remove", write("9a", []byte{1}, false, true), connect.CodeInvalidArgument, reasonCertificate, sentNothing)
	wantOutcome(t, "slot f9", write("f9", []byte{1}, true, false), connect.CodeInvalidArgument, reasonSlot, sentNothing)
	_, err := r.readCertificate("f9")
	wantOutcome(t, "read of slot f9", err, connect.CodeInvalidArgument, reasonSlot, sentNothing)
	wantOutcome(t, "an object is there", write("9a", []byte{1}, false, false), connect.CodeAlreadyExists, reasonOccupied, sentNothing)
	if err := write("9a", []byte{2}, true, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.readCertificate("9a"); !bytes.Equal(got, []byte{2}) {
		t.Errorf("after replace: %x", got)
	}
	if err := write("9a", nil, false, true); err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, "remove of nothing", write("9a", nil, false, true), connect.CodeNotFound, reasonAbsent, sentNothing)
	pivtest.RequireNoForbidden(t, c.card)
	// An object that is not of the plain form is there, and is not read.
	c.card.PutObject(pivtest.ObjectSlot9A, []byte{0x53, 0x06, 0x70, 0x01, 0xAA, 0x71, 0x01, 0x01})
	_, err = r.readCertificate("9a")
	wantOutcome(t, "a compressed certificate", err, connect.CodeFailedPrecondition, reasonCertificate, sentNothing)
	wantOutcome(t, "a write over it", write("9a", []byte{1}, false, false), connect.CodeAlreadyExists, reasonOccupied, sentNothing)
}

// The object on the card is what the PIV standard writes: 53 { 70 <the octets>, 71 00, FE }.
func TestTheWrappingOfTheCertificateObject(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	cert := []byte("the octets of the host")
	if err := r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Certificate: cert, ManagementKey: bytes.Clone(factoryManagementKey)}); err != nil {
		t.Fatal(err)
	}
	// The card itself is asked, below the driver.
	c.card.PowerOn()
	c.card.Exchange([]byte{0, 0xA4, 4, 0, 5, 0xA0, 0, 0, 3, 8})
	resp, _ := c.card.Exchange([]byte{0, 0xCB, 0x3F, 0xFF, 5, 0x5C, 3, 0x5F, 0xC1, 0x0A, 0})
	if want := append(pivtest.CertificateObject(cert), 0x90, 0x00); !bytes.Equal(resp, want) {
		t.Errorf("the object is %x, want %x", resp, want)
	}
}

// An answer that does not say whether the command was carried out is the outcome "unknown", with what may have changed, whichever it was;
// the session is ended and nothing is repeated.
func TestAnUnclearAnswerIsUnknown(t *testing.T) {
	for _, sw := range []uint16{0x6581, 0x6F00, 0x6300} {
		for _, carry := range []bool{false, true} {
			w := newWorld(t)
			fc, wc := w.addWordCard(pivtest.Options{}, 0x47, sw, carry)
			r := w.run(cardOptions())
			wc.on = true
			_, err := r.makeKey("root", factoryManagementKey)
			wantOutcome(t, "MakeKey", err, connect.CodeInternal, reasonStore, isUnknown, partKey)
			want := no
			if carry {
				want = yes
			}
			if s := slotState(t, r.describe(t), "9c"); s.GetKey() != want || s.GetServed() != carry {
				t.Errorf("%04X, carried out %t: %v", sw, carry, s)
			}
			if n := fc.dev.ClaimAttempts(); n != 2 {
				t.Errorf("%d claims, want a second session", n)
			}
		}
	}
	// A PIN that may have changed is wiped: the driver would spend a try with the old one.
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{}, 0x24, 0x6581, true)
	r := w.run(cardOptions())
	if err := r.doUnlock(factoryPIN, holdOperation); err != nil {
		t.Fatal(err)
	}
	wc.on = true
	wantOutcome(t, "ChangePin", r.changePin(factoryPIN, testPIN, false), connect.CodeInternal, reasonStore, isUnknown, partPIN, partPINTries)
	if !r.status(t).GetLocked() {
		t.Error("the driver still holds the old PIN")
	}
}

// Two callers at once: the calls run one after the other, each whole, and exactly one wins.
func TestTwoCallersAtOnce(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	both := func(call func(i int) error) (errs [2]error) {
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { errs[i] = call(i) })
		}
		wg.Wait()
		return errs
	}
	pins := [2]string{"first-1", "secnd-2"}
	errs := both(func(i int) error { return r.changePin(factoryPIN, pins[i], false) })
	win := 0
	if errs[0] != nil {
		win = 1
	}
	if errs[win] != nil {
		t.Fatalf("nobody won: %v", errs)
	}
	wantOutcome(t, "the second caller", errs[1-win], connect.CodePermissionDenied, reasonPIN, wasAnswered, partPINTries)
	if err := r.doUnlock(pins[win], holdOperation); err != nil {
		t.Fatalf("the PIN is not the winner's: %v", err)
	}
	errs = both(func(int) error { _, err := r.makeKey("root", factoryManagementKey); return err })
	win = 0
	if errs[0] != nil {
		win = 1
	}
	if errs[win] != nil {
		t.Fatalf("nobody won: %v", errs)
	}
	wantOutcome(t, "the second caller", errs[1-win], connect.CodeAlreadyExists, reasonOccupied, sentNothing)
	if n := countINS(c.card, 0x47); n != 1 {
		t.Errorf("%d keys made", n)
	}
}

// A card swapped for another between two calls gets nothing: the driver is bound to the serial, and finds its card again when it is back.
func TestACardSwappedForAnotherIsNotTouched(t *testing.T) {
	w := newWorld(t)
	mine := w.addCard(pivtest.Options{Serial: 1111}, attestAs{})
	o := cardOptions()
	o.Serial = 1111
	r := w.run(o)
	other := w.addCard(pivtest.Options{Serial: 2222}, attestAs{})
	mine.dev.FailNext(usbccidtest.DirOut, usbccid.ErrGone)
	plug := func(c *fakeCard) {
		w.bus.mu.Lock()
		defer w.bus.mu.Unlock()
		w.bus.cards = []*fakeCard{c}
	}
	plug(other)
	for range 2 {
		wantOutcome(t, "ChangePin", r.changePin(factoryPIN, testPIN, false), connect.CodeUnavailable, reasonCard, sentNothing)
		_, err := r.makeKey("root", factoryManagementKey)
		wantOutcome(t, "MakeKey", err, connect.CodeUnavailable, reasonCard, sentNothing)
	}
	for _, e := range other.card.Log() {
		if e.INS != 0xA4 && e.INS != 0xF8 {
			t.Errorf("the other card got INS %02X", e.INS)
		}
	}
	plug(mine)
	if err := r.changePin(factoryPIN, testPIN, false); err != nil {
		t.Errorf("the card is back: %v", err)
	}
}

// A caller that goes while the card waits for a touch: the driver waits for the card, and then sends nothing that changes it.
func TestACanceledCallerWhileTheCardWaitsForATouch(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{ManagementKey: hostKey, ManagementKeyTouch: true}, attestAs{})
	r := w.run(cardOptions())
	svc := cardService{s: r.s}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The caller goes with the first command of the call that names the management key.
	calls := 0
	r.s.d.now = func() time.Time {
		if calls++; calls == 2 { // the clock is read right after the authentication
			cancel()
		}
		return w.clock.Now()
	}
	c.card.Touch(time.Second)
	_, err := svc.MakeKey(ctx, connect.NewRequest(&cardv1alpha1.MakeKeyRequest{Purpose: "root", ManagementKey: bytes.Clone(hostKey)}))
	wantOutcome(t, "MakeKey", err, connect.CodeCanceled, reasonCanceled, sentNothing)
	if countINS(c.card, 0x47) != 0 {
		t.Error("the key was made for a caller that had gone")
	}
	if s := slotState(t, r.describe(t), "9c"); s.GetKey() != no {
		t.Errorf("%v", s)
	}
}

// A caller that is gone before its call has the card gets a refusal too, and the card nothing.
func TestACanceledCallerInTheQueue(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	r := w.run(cardOptions())
	before := len(c.card.Log())
	r.s.card <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := cardService{s: r.s}.ChangePin(ctx, connect.NewRequest(&cardv1alpha1.ChangePinRequest{CurrentPin: []byte(factoryPIN), NewPin: []byte(testPIN)}))
	<-r.s.card
	wantOutcome(t, "ChangePin", err, connect.CodeCanceled, reasonCanceled, sentNothing)
	if len(c.card.Log()) != before {
		t.Error("the card was used")
	}
}
