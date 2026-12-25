package yubikey

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/attesttest"
	"atoom.id/key/pivattest/pivtest"
)

const (
	failsChain      = cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_CHAIN
	failsStatement  = cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_STATEMENT
	failsUnreadable = cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_UNREADABLE
	failsNoneNow    = cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_NONE_NOW
)

func (r running) unaccepted(slot string) (*cardv1alpha1.ReadUnacceptedAttestationResponse, error) {
	res, err := r.card.ReadUnacceptedAttestation(context.Background(), connect.NewRequest(&cardv1alpha1.ReadUnacceptedAttestationRequest{Slot: slot}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// readsOnly reads the attestation of slot 9c and holds the call to reading: GET METADATA, ATTEST and the rest of a long answer.
func readsOnly(t *testing.T, r running, c *pivtest.Card, want cardv1alpha1.AttestationFailure) *cardv1alpha1.ReadUnacceptedAttestationResponse {
	t.Helper()
	before := len(c.Log())
	res, err := r.unaccepted("9c")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c.Log()[before:] {
		if !slices.Contains([]byte{0xF7, 0xF9, 0xC0}, e.INS) {
			t.Errorf("the call sent the instruction %02X", e.INS)
		}
	}
	if res.GetFailure() != want {
		t.Errorf("failure %v, want %v", res.GetFailure(), want)
	}
	pivtest.RequireNoForbidden(t, c)
	return res
}

// notServed holds the key of the purpose to being absent from the key port.
func notServed(t *testing.T, r running) {
	t.Helper()
	_, err := r.key.Attest(context.Background(), connect.NewRequest(&keyv1alpha1.AttestRequest{Purpose: "root"}))
	wantRefusal(t, "Attest", err, connect.CodeNotFound, reasonAbsent)
	if s := slotState(t, r.describe(t), "9c"); s.GetServed() {
		t.Errorf("slot 9c is served: %v", s)
	}
}

// A maker's issuer that the driver does not pin: the host gets both certificates, which its own longer list accepts, and the key stays
// not served. So in the session that made the key, and in one started with StartWithRefusedKeys.
func TestTheAttestationOfAKeyOfAnUnknownIssuer(t *testing.T) {
	w := newWorld(t)
	newer, err := attesttest.NewPKI(attesttest.PKIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := w.addCard(pivtest.Options{}, attestAs{pki: newer})
	c.card.PutObject(pivtest.ObjectAttestation, pivtest.CertificateObject(newer.F9.Raw))
	o := cardOptions()
	r := w.run(o)
	_, err = r.unaccepted("9c")
	wantOutcome(t, "an empty slot", err, connect.CodeNotFound, reasonAbsent, sentNothing)
	_, err = r.makeKey("root", factoryManagementKey)
	wantOutcome(t, "MakeKey", err, connect.CodeFailedPrecondition, reasonAttestation, wasAnswered, partKey)

	check := func(r running) {
		t.Helper()
		res := readsOnly(t, r, c.card, failsChain)
		ev, err := verifierOf(t, newer).VerifyDER(res.GetUnacceptedAttestation(), res.GetUnacceptedAttestationSigner())
		if err != nil || !ev.Generated || ev.Slot != 0x9c {
			t.Errorf("the host's own list: %+v, %v", ev, err)
		}
		notServed(t, r)
	}
	check(r)
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	o.Card.StartWithRefusedKeys = true
	check(w.run(o))
}

// An attestation that says something else than what is declared, and one that is no certificate.
func TestTheAttestationThatDoesNotMatchOrDoesNotParse(t *testing.T) {
	for name, tc := range map[string]struct {
		o    pivtest.Options
		a    attestAs
		want cardv1alpha1.AttestationFailure
	}{
		"another PIN policy": {a: attestAs{pin: 2}, want: failsStatement},
		"another serial":     {a: attestAs{serial: 7}, want: failsStatement},
		"no certificate":     {o: pivtest.Options{Attest: func(pivtest.Statement) []byte { return []byte("no certificate") }}, want: failsUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			c := w.addCard(tc.o, tc.a)
			r := w.run(cardOptions())
			_, err := r.makeKey("root", factoryManagementKey)
			wantOutcome(t, "MakeKey", err, connect.CodeFailedPrecondition, reasonAttestation, wasAnswered, partKey)
			res := readsOnly(t, r, c.card, tc.want)
			if len(res.GetUnacceptedAttestation()) == 0 || !bytes.Equal(res.GetUnacceptedAttestationSigner(), w.pki.F9.Raw) {
				t.Errorf("the certificates: %d and %d octets", len(res.GetUnacceptedAttestation()), len(res.GetUnacceptedAttestationSigner()))
			}
			notServed(t, r)
		})
	}
}

// A key whose metadata already differs from the declaration (here the touch policy) is refused before the card is asked to attest it in the
// check: the call asks for the certificate all the same.
func TestTheAttestationOfAKeyOfAnotherPolicy(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	other := cardOptions()
	other.Purposes[0].TouchPolicy = "never"
	first := w.run(other)
	if _, err := first.makeKey("root", factoryManagementKey); err != nil {
		t.Fatal(err)
	}
	_, err := first.unaccepted("9c")
	wantOutcome(t, "a served key", err, connect.CodeFailedPrecondition, reasonServed, sentNothing)
	for _, slot := range []string{"9a", "f9", "", "9C"} {
		_, err := first.unaccepted(slot)
		wantOutcome(t, "slot "+slot, err, connect.CodeInvalidArgument, reasonSlot, sentNothing)
	}
	if err := first.s.Close(); err != nil {
		t.Fatal(err)
	}
	o := cardOptions()
	o.Card.StartWithRefusedKeys = true
	r := w.run(o)
	if res := readsOnly(t, r, c.card, failsStatement); len(res.GetUnacceptedAttestation()) == 0 {
		t.Error("no certificate")
	}
	notServed(t, r)
}

// An ATTEST that fails is "unreadable"; once it answers again nothing fails, and the call still does not take the key into service.
func TestTheAttestationThatTheCardDoesNotGive(t *testing.T) {
	w := newWorld(t)
	fc, wc := w.addWordCard(pivtest.Options{}, 0xF9, 0x6F00, false)
	r := w.run(cardOptions())
	wc.on = true
	_, err := r.makeKey("root", factoryManagementKey)
	wantOutcome(t, "MakeKey", err, connect.CodeUnavailable, reasonUnread, wasAnswered, partKey)
	res, err := r.unaccepted("9c")
	if err != nil || res.GetFailure() != failsUnreadable || len(res.GetUnacceptedAttestation()) != 0 {
		t.Fatalf("%v, %v", res, err)
	}
	wc.on = false
	if res := readsOnly(t, r, fc.card, failsNoneNow); len(res.GetUnacceptedAttestation()) == 0 {
		t.Error("no certificate")
	}
	if s := slotState(t, r.describe(t), "9c"); s.GetServed() {
		t.Errorf("the call took the key into service: %v", s)
	}
}
