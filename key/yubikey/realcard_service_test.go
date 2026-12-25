//go:build atoom_card && linux

package yubikey

import (
	"bytes"
	"context"
	"os"
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/yubikey/internal/piv"
)

// TestRealCardService runs every call of the card service against a REAL card in factory state whose slot 95 is empty. A person stays at
// the card: the test says before each step whether to touch it.
//
// WHAT IT LEAVES. It ends with the factory PIN, PUK and management key (AES-192, no touch) and with slot 95 and its certificate object
// empty, also when a step fails. Two things may stay: the card's own "factory" flags may say "no" for values that are the factory ones
// (no source says whether the card compares or remembers), and the next key in slot 95 is another one. When the test itself is stopped (the card
// pulled out, the process killed), the card holds the values below, which are constants for that reason: PIN testPIN, PUK testPUK,
// management key hostKey. NEVER run it with a card that holds anything of value.
func TestRealCardService(t *testing.T) {
	o := realCard(t)
	if os.Getenv("ATOOM_YUBIKEY_SETUP") != "1" {
		t.Skip("ATOOM_YUBIKEY_SETUP=1 is not set: this test changes the PIN, the PUK and the management key of the card")
	}
	o.Purposes = []purpose.Declaration{decl("root", ES384, "95", purpose.PolicyAlways, purpose.PolicyAlways)}
	o.Card = &CardOptions{Allow: allowAll}
	r := serveReal(t, o)

	d := r.describe(t)
	t.Logf("firmware %s, PIN %v, PUK %v, management key %v", d.GetFirmware(), d.GetPin(), d.GetPuk(), d.GetManagementKey())
	yes, no := cardv1alpha1.Answer_ANSWER_YES, cardv1alpha1.Answer_ANSWER_NO
	if d.GetPin().GetFactory() != yes || d.GetPuk().GetFactory() != yes || d.GetManagementKey().GetFactory() != yes || d.GetManagementKey().GetTouch() != no ||
		d.GetPin().GetTriesLeft() != 3 || d.GetPuk().GetTriesLeft() != 3 || slotState(t, d, "95").GetKey() != no {
		t.Fatal("the card is not in factory state with slot 95 empty: nothing was changed")
	}
	_, err := r.readCertificate("95")
	wantOutcome(t, "the certificate object of slot 95", err, connect.CodeNotFound, reasonAbsent, sentNothing)

	back := &restore{t: t, r: r}
	t.Cleanup(back.run)

	res, err := r.checkManagementKey(otherKey)
	if err != nil || res.GetResult() != cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_WRONG {
		t.Fatalf("a wrong management key on a card that needs no touch: %v %v", res, err)
	}

	back.pin = true
	if err := r.changePin(factoryPIN, testPIN, false); err != nil {
		t.Fatal(err)
	}
	back.puk = true
	if err := r.changePuk(factoryPUK, testPUK, false); err != nil {
		t.Fatal(err)
	}
	if err := r.checkPuk(testPUK, false); err != nil {
		t.Fatalf("CheckPuk of the new PUK: %v", err)
	}
	back.management = true
	if err := r.setManagementKey(factoryManagementKey, hostKey); err != nil {
		t.Fatal(err)
	}
	d = r.describe(t)
	if d.GetPin().GetFactory() != no || d.GetPuk().GetFactory() != no || d.GetManagementKey().GetFactory() != no || d.GetManagementKey().GetTouch() != yes {
		t.Fatalf("after the change: %v %v %v", d.GetPin(), d.GetPuk(), d.GetManagementKey())
	}

	t.Log("1: TOUCH the card (the right management key)")
	res, err = r.checkManagementKey(hostKey)
	if err != nil || res.GetResult() != cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT {
		t.Fatalf("the management key: %v %v", res, err)
	}
	t.Log("2: TOUCH the card, if it blinks (a wrong management key: note how long it takes)")
	res, err = r.checkManagementKey(otherKey)
	if err != nil || res.GetResult() == cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT {
		t.Fatalf("a wrong management key: %v %v", res, err)
	}
	t.Logf("MEASURED: a wrong management key, touched: refused after %d ms", res.GetWaitedMs())
	t.Log("3: do NOT touch the card (the right management key: note how long it takes)")
	res, err = r.checkManagementKey(hostKey)
	if err != nil || res.GetResult() == cardv1alpha1.ManagementKeyCheck_MANAGEMENT_KEY_CHECK_RIGHT {
		t.Fatalf("the management key with no touch: %v %v", res, err)
	}
	t.Logf("MEASURED: the right management key, not touched: refused after %d ms", res.GetWaitedMs())
	// The power cycle after a call ends the authentication: the card refuses a command that needs it.
	if err := r.s.sess.card.DeleteKey(0x95, r.s.budget); err == nil || piv.SW(err) != piv.SWSecurity {
		t.Errorf("MEASURED: DELETE KEY of the empty slot 95 with no management key authenticated: %v, want 6982", err)
	}

	t.Log("4a: TOUCH the card (WriteCertificate, a placeholder in the empty slot)")
	back.certificate = true
	placeholder := []byte("placeholder before the key")
	if err := r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "95", Certificate: placeholder, ManagementKey: bytes.Clone(hostKey)}); err != nil {
		t.Fatal(err)
	}
	t.Log("4: TOUCH the card (MakeKey)")
	back.key = true
	k, err := r.makeKey("root", hostKey)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.readCertificate("95"); err != nil || !bytes.Equal(got, placeholder) {
		t.Errorf("MEASURED: the placeholder after MakeKey: %q %v", got, err)
	}
	at, err := r.key.Attest(context.Background(), connect.NewRequest(&keyv1alpha1.AttestRequest{Purpose: "root"}))
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.key.VerifyAttestation(context.Background(), connect.NewRequest(&keyv1alpha1.VerifyAttestationRequest{
		Attestation: at.Msg.GetAttestation(), AttestationSigner: at.Msg.GetAttestationSigner()}))
	if err != nil || !bytes.Equal(v.Msg.GetSpkiDer(), k.GetSpkiDer()) || v.Msg.GetSlot() != "95" || v.Msg.GetPinPolicy() != "always" || v.Msg.GetTouchPolicy() != "always" {
		t.Fatalf("the attestation: %v %v", v, err)
	}
	if s := slotState(t, r.describe(t), "95"); s.GetOrigin() != "generated" || !bytes.Equal(s.GetSpkiDer(), k.GetSpkiDer()) {
		t.Errorf("slot 95: %v", s)
	}

	cert := bytes.Repeat([]byte("placeholder "), 300)[:piv.MaxCertificate]
	t.Log("5: TOUCH the card (WriteCertificate, the largest)")
	if err := r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "95", Certificate: cert, Replace: true, ManagementKey: bytes.Clone(hostKey)}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.readCertificate("95"); err != nil || !bytes.Equal(got, cert) {
		t.Errorf("the certificate came back as %d octets: %v", len(got), err)
	}
	t.Log("6: TOUCH the card (WriteCertificate, remove)")
	if err := r.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "95", Remove: true, ManagementKey: bytes.Clone(hostKey)}); err != nil {
		t.Fatal(err)
	}
	_, err = r.readCertificate("95")
	wantOutcome(t, "a removed certificate object", err, connect.CodeNotFound, reasonAbsent, sentNothing)
	back.certificate = false

	t.Log("7: TOUCH the card (DeleteKey)")
	if err := r.deleteKey("95", k.GetSpkiDer(), hostKey); err != nil {
		t.Fatal(err)
	}
	if s := slotState(t, r.describe(t), "95"); s.GetKey() != no {
		t.Errorf("slot 95: %v", s)
	}
	back.key = false

	for i := range 3 {
		if err := r.changePin("wrong-0", "abcdef", i == 2); err == nil {
			t.Fatal("a wrong PIN was taken")
		}
	}
	before := r.describe(t).GetPuk().GetTriesLeft()
	if err := r.unblockPin(testPUK, testPIN, false); err != nil {
		t.Fatal(err)
	}
	if p := r.describe(t); p.GetPin().GetTriesLeft() != 3 {
		t.Errorf("after UnblockPin: %v", p.GetPin())
	} else {
		t.Logf("MEASURED: tries of the PUK before UnblockPin %d, after %d", before, p.GetPuk().GetTriesLeft())
	}
	if err := r.doUnlock(testPIN, holdOperation); err != nil {
		t.Errorf("the PIN of UnblockPin: %v", err)
	}
}

// TestRealCardPukTries measures on a REAL card in factory state whether UnblockPin gives the used tries of the PUK back. The standard
// leaves it open. It needs no touch and no management key, and it uses no key slot. It spends a try of the PUK twice, one at a time, and blocks the PIN once.
// It ends with the factory PIN and PUK and all tries. When the test itself is stopped, the card may hold the PIN testPIN, or a blocked PIN
// that the factory PUK unblocks. NEVER run it with a card that holds anything of value.
func TestRealCardPukTries(t *testing.T) {
	o := realCard(t)
	if os.Getenv("ATOOM_YUBIKEY_PUK_TRIES") != "1" {
		t.Skip("ATOOM_YUBIKEY_PUK_TRIES=1 is not set: this test changes the PIN of the card and spends a try of its PUK")
	}
	o.Purposes = []purpose.Declaration{decl("root", ES384, "95", purpose.PolicyAlways, purpose.PolicyAlways)}
	o.Card = &CardOptions{Allow: allowAll}
	measurePukTries(t, serveReal(t, o))
}

func measurePukTries(t *testing.T, r running) {
	d := r.describe(t)
	t.Logf("firmware %s, PIN %v, PUK %v", d.GetFirmware(), d.GetPin(), d.GetPuk())
	yes := cardv1alpha1.Answer_ANSWER_YES
	if d.GetPin().GetFactory() != yes || d.GetPuk().GetFactory() != yes || d.GetPin().GetTriesLeft() != 3 || d.GetPuk().GetTriesLeft() != 3 {
		t.Fatal("the PIN and the PUK are not in factory state with three tries: nothing was changed")
	}
	back := &restore{t: t, r: r}
	t.Cleanup(back.run)

	// CheckPuk: the card has no command that only checks, so these are changes of the PUK to itself. Measured on firmware 5.8.0: the card
	// takes the factory PUK as a new value, keeps saying "factory" and gives the tries back after a right check.
	if err := r.checkPuk(factoryPUK, false); err != nil {
		t.Fatalf("MEASURED: CheckPuk of the factory PUK: %v", err)
	}
	t.Logf("MEASURED: the factory flag of the PUK after CheckPuk: %v", r.describe(t).GetPuk().GetFactory())
	if err := r.checkPuk("wrong-00", false); err == nil {
		t.Fatal("a wrong PUK was taken")
	}
	if n := r.describe(t).GetPuk().GetTriesLeft(); n != 2 {
		t.Fatalf("the PUK after one wrong check: %d tries, want 2", n)
	}
	if err := r.checkPuk(factoryPUK, false); err != nil {
		t.Fatal(err)
	}
	if n := r.describe(t).GetPuk().GetTriesLeft(); n != 3 {
		t.Fatalf("the PUK after a right check: %d tries, want 3", n)
	}

	back.pin = true
	if err := r.changePin(factoryPIN, testPIN, false); err != nil {
		t.Fatal(err)
	}
	if err := r.changePuk("wrong-00", testPUK, false); err == nil {
		back.puk = true
		t.Fatal("a wrong PUK was taken")
	}
	if n := r.describe(t).GetPuk().GetTriesLeft(); n != 2 {
		t.Fatalf("the PUK after one wrong value: %d tries, want 2", n)
	}
	for i := range 3 {
		if err := r.changePin("wrong-0", "abcdef", i == 2); err == nil {
			t.Fatal("a wrong PIN was taken")
		}
	}
	if err := r.unblockPin(factoryPUK, testPIN, false); err != nil {
		t.Fatal(err)
	}
	p := r.describe(t)
	if p.GetPin().GetTriesLeft() != 3 {
		t.Errorf("after UnblockPin: %v", p.GetPin())
	}
	t.Logf("MEASURED: tries of the PUK before UnblockPin 2, after %d", p.GetPuk().GetTriesLeft())
	// The right PUK gives all its tries back, whatever UnblockPin did.
	if n := p.GetPuk().GetTriesLeft(); n != 3 {
		if err := r.changePuk(factoryPUK, testPUK, false); err != nil {
			t.Fatal(err)
		}
		back.puk = true
	}
}

// The same steps on the simulated card, so that a mistake in them is found before a person stands at a real one.
func TestPukTriesOnTheSimulatedCard(t *testing.T) {
	w := newWorld(t)
	w.addCard(pivtest.Options{}, attestAs{})
	measurePukTries(t, w.run(cardOptions()))
}

// restore puts the factory values back. The card service sets none of them (a new value is never a factory one, and a management key
// needs a touch), so this goes below it.
type restore struct {
	t                                      *testing.T
	r                                      running
	pin, puk, management, key, certificate bool
}

func (b *restore) run() {
	t, s := b.t, b.r.s
	release, cerr := s.enter(context.Background(), "restore")
	if cerr != nil {
		t.Errorf("NOT RESTORED: %v", cerr)
		return
	}
	defer release()
	sess, cerr := s.session(context.Background(), "restore")
	if cerr != nil {
		t.Errorf("NOT RESTORED: %v: the card may hold the values named at this test", cerr)
		return
	}
	step := func(what string, err error) {
		if err != nil {
			t.Errorf("NOT RESTORED: %s: %v", what, err)
			return
		}
		t.Logf("restored: %s", what)
	}
	if b.management {
		t.Log("LAST: TOUCH the card (the factory management key comes back)")
		mk, err := sess.card.ManagementKey(s.budget)
		if err == nil && mk.Touch {
			err = sess.card.Authenticate(piv.AlgAES192, hostKey, s.touchB)
			if err == nil && b.certificate {
				step("the certificate object of slot 95", sess.card.PutCertificate(0x95, nil, s.budget))
			}
			if err == nil && b.key {
				step("slot 95", sess.card.DeleteKey(0x95, s.budget))
			}
			if err == nil {
				// SET MANAGEMENT KEY with P2 FF, no touch: the driver has no function for it.
				var resp []byte
				resp, err = sess.reader.Transmit(append([]byte{0x00, 0xFF, 0xFF, 0xFF, 27, piv.AlgAES192, 0x9B, 24}, factoryManagementKey...), s.touchB)
				if err == nil && !bytes.Equal(resp, []byte{0x90, 0x00}) {
					t.Errorf("SET MANAGEMENT KEY: %x", resp)
				}
			}
		}
		step("the management key", err)
	}
	if b.puk {
		step("the PUK", sess.card.ChangeReference(piv.RefPUK, []byte(testPUK), []byte(factoryPUK), s.budget))
	}
	if b.pin {
		err := sess.card.ChangeReference(piv.RefPIN, []byte(testPIN), []byte(factoryPIN), s.budget)
		if err != nil {
			// The test stopped while the PIN was blocked.
			err = sess.card.ResetRetry([]byte(factoryPUK), []byte(factoryPIN), s.budget)
		}
		step("the PIN", err)
	}
	for _, ref := range []byte{piv.RefPIN, piv.RefPUK, piv.RefManagementKey} {
		if f, err := sess.card.Facts(ref, s.budget); err == nil && f.Default != nil {
			t.Logf("MEASURED: the factory flag of reference %02x after the factory value was set again: %t", ref, *f.Default)
		}
	}
}
