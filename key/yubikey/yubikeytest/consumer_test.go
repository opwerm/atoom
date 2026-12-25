package yubikeytest_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/gen/atoom/key/card/v1alpha1/cardv1alpha1connect"
	"atoom.id/key/pivattest"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
)

// A consumer's own verifier, pinned to the simulated maker, accepts the attestation that MakeKey gives back.
func TestTheAttestationOfANewKeyAgainstTheSimulatedMaker(t *testing.T) {
	ctx := context.Background()
	sim, setup, key := born(t)
	made, err := setup.MakeKey(ctx, "root", key)
	if err != nil {
		t.Fatal(err)
	}
	// MakeKey reads the attestation once: what it gives back is that one.
	if n := sim.Received(yubikeytest.Command(0xF9)); n != 1 { // 0xF9: ATTEST
		t.Errorf("the card was asked for an attestation %d times", n)
	}
	vendor := sim.Vendor()
	asPEM := func(der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}) }
	var bundle []byte
	for _, c := range vendor.Intermediates {
		bundle = append(bundle, asPEM(c.Raw)...)
	}
	sum := sha256.Sum256(vendor.Root.Raw)
	verifier, err := pivattest.NewVerifierFromPEM(asPEM(vendor.Root.Raw), bundle, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := verifier.VerifyDER(made.Attestation, made.AttestationSigner)
	if err != nil || !ev.Generated || !ev.HasSerial {
		t.Fatalf("the consumer's verifier: %+v, %v", ev, err)
	}
	// What a caller writes to what it got changes nothing in the driver or in the simulation.
	vendor.Root.Raw[0] ^= 1
	if again := sim.Vendor(); again.Root.Raw[0] == vendor.Root.Raw[0] {
		t.Error("Vendor gives the certificates of the simulation itself")
	}
}

func TestAStartErrorComesBack(t *testing.T) {
	options := yubikeytest.DefaultOptions()
	options.Serial = 1111111
	_, err := yubikeytest.Start(t, yubikeytest.Options{Service: &options, Card: pivtest.Options{Serial: 2222222}})
	if !errors.Is(err, yubikey.ErrNoCard) || errors.Is(err, yubikey.ErrFirmwareFloor) {
		t.Fatalf("another serial: %v", err)
	}
	_, err = yubikeytest.Start(t, yubikeytest.Options{Card: pivtest.Options{Firmware: [3]byte{5, 4, 3}}})
	var problems *yubikey.Problems
	if !errors.Is(err, yubikey.ErrFirmwareFloor) || errors.Is(err, yubikey.ErrNoCard) || !errors.As(err, &problems) ||
		err.Error() != "yubikey: refused: [card.firmware: below the floor of 5.7.0]" {
		t.Fatalf("an old firmware: %v", err)
	}
	sim, err := yubikeytest.Start(t, yubikeytest.Options{})
	if err != nil || sim.Service() == nil {
		t.Fatal(err)
	}
}

// State and Describe agree on "factory": both are about the present value, as measured on firmware 5.8.0.
func TestStateAndDescribeAgreeOnFactory(t *testing.T) {
	ctx := context.Background()
	sim := yubikeytest.New(t, yubikeytest.Options{})
	setup, err := sim.Service().CardSetup()
	if err != nil {
		t.Fatal(err)
	}
	agree := func(when string, pin, puk, management bool) {
		t.Helper()
		d, err := setup.Describe(ctx)
		if err != nil {
			t.Fatal(err)
		}
		st := sim.State()
		said := [3]bool{d.PIN.Factory == yubikey.CardYes, d.PUK.Factory == yubikey.CardYes, d.ManagementKey.Factory == yubikey.CardYes}
		held := [3]bool{st.PIN.Factory, st.PUK.Factory, st.ManagementKeyFactory}
		if want := [3]bool{pin, puk, management}; said != want || held != want {
			t.Errorf("%s: Describe says %v, State %v, want %v (PIN, PUK, management key)", when, said, held, want)
		}
	}
	agree("a new card", true, true, true)
	if err := setup.CheckPuk(ctx, []byte(pivtest.DefaultPUK), false); err != nil {
		t.Fatal(err)
	}
	agree("after CheckPuk of the factory PUK", true, true, true)
	if err := setup.ChangePuk(ctx, []byte(pivtest.DefaultPUK), []byte("24681357"), false); err != nil {
		t.Fatal(err)
	}
	if err := setup.SetManagementKey(ctx, pivtest.DefaultManagementKey, []byte("host-made management key")); err != nil {
		t.Fatal(err)
	}
	agree("after two changes", true, false, false)
}

func TestNothingThereAndNoCard(t *testing.T) {
	ctx := context.Background()
	sim, setup, key := born(t)
	_, err := setup.ReadCertificate(ctx, "9c")
	if !errors.Is(err, yubikey.ErrCardAbsent) || errors.Is(err, yubikey.ErrNoCard) {
		t.Fatalf("a slot with no certificate: %v", err)
	}
	if err := setup.DeleteKey(ctx, "9c", []byte("expected"), key); !errors.Is(err, yubikey.ErrCardAbsent) {
		t.Fatalf("a slot with no key: %v", err)
	}
	// The card goes and does not come back: the call that lost it says it is gone, and the next that there is none.
	sim.PullBefore(yubikeytest.Point{})
	if _, err := setup.Describe(ctx); !errors.Is(err, yubikey.ErrCardGone) {
		t.Fatalf("got %v", err)
	}
	for name, err := range map[string]error{
		"a card call": func() error { _, err := setup.Describe(ctx); return err }(),
		"Unlock":      sim.Service().Unlocker().Unlock(ctx, []byte(pivtest.DefaultPIN), yubikey.PINHoldOperation),
	} {
		var cerr *yubikey.CardError
		if !errors.Is(err, yubikey.ErrNoCard) || !errors.Is(err, yubikey.ErrCardGone) || !errors.As(err, &cerr) || cerr.Reason() != "card" {
			t.Errorf("%s with no card: %v", name, err)
		}
	}
}

// A rule that lets a certificate be written and not replaced or removed, on both paths.
func TestTheRuleSeesAReplaceAndARemove(t *testing.T) {
	ctx := context.Background()
	options := yubikeytest.DefaultOptions()
	var seen []yubikey.CardCall
	options.Card.Allow = func(_ context.Context, call yubikey.CardCall) error {
		if call.Verb == "WriteCertificate" {
			seen = append(seen, call)
			if call.Replace || call.Remove {
				return errors.New("not here")
			}
		}
		return nil
	}
	sim := yubikeytest.New(t, yubikeytest.Options{Service: &options})
	setup, err := sim.Service().CardSetup()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	path, handler, err := sim.Service().CardHandler()
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	defer server.Close()
	remote := cardv1alpha1connect.NewCardServiceClient(server.Client(), server.URL)
	key := pivtest.DefaultManagementKey

	if err := setup.WriteCertificate(ctx, yubikey.CardCertificateWrite{Slot: "9c", Certificate: []byte("first")}, key); err != nil {
		t.Fatal(err)
	}
	sent, received := sim.Received(yubikeytest.PutData), sim.Received(yubikeytest.AnyCommand)
	for name, w := range map[string]yubikey.CardCertificateWrite{
		"replace": {Slot: "9c", Certificate: []byte("second"), Replace: true},
		"remove":  {Slot: "9c", Remove: true},
	} {
		err := setup.WriteCertificate(ctx, w, key)
		var cerr *yubikey.CardError
		if !errors.As(err, &cerr) || cerr.Reason() != "caller" || cerr.Sent() {
			t.Errorf("%s in Go: %v", name, err)
		}
		_, err = remote.WriteCertificate(ctx, connect.NewRequest(&cardv1alpha1.WriteCertificateRequest{
			Slot: w.Slot, Certificate: w.Certificate, Replace: w.Replace, Remove: w.Remove, ManagementKey: append([]byte(nil), key...)}))
		if reason, _ := refusal.Reason(err); reason != "caller" {
			t.Errorf("%s over RPC: %v", name, err)
		}
	}
	if sim.Received(yubikeytest.PutData) != sent || sim.Received(yubikeytest.AnyCommand) != received {
		t.Error("a refused call reached the card")
	}
	if len(seen) != 5 || seen[0].Replace || seen[0].Remove || seen[0].Slot != "9c" {
		t.Errorf("the rule saw %+v", seen)
	}

	// The same attestation over RPC, in two added fields.
	made, err := remote.MakeKey(ctx, connect.NewRequest(&cardv1alpha1.MakeKeyRequest{Purpose: "root",
		ManagementKey: append([]byte(nil), key...)}))
	if err != nil {
		t.Fatal(err)
	}
	if len(made.Msg.GetAttestation()) == 0 || len(made.Msg.GetAttestationSigner()) == 0 {
		t.Error("MakeKey over RPC gives no attestation")
	}
}
