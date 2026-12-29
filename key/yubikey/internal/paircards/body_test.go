// Package paircards is a private one-off test: the proven form of key/pair with its P-384 halves on real cards, one card or two. Each card
// is reached over USB by its own instance of key/yubikey, bound to its serial AND its port: no pcscd, and no other card is opened. The body
// runs over simulated cards (sim_test.go) and over real YubiKeys (real_test.go).
//
// Every card is checked completely before the first write to any of them. On a card it makes at most ONE key, of the wrapping purpose, in
// its slot. It prints no PIN, no serial, no shared secret, no key and no public half.
package paircards

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pair"
	"atoom.id/key/purpose"
	"atoom.id/key/slotplan"
	"atoom.id/key/yubikey"
)

// factoryPIN is the PIN of a card that nobody has set up. It is sent once to each card.
const factoryPIN, factoryTries = "123456", 3

// wrapping is the purpose of the one key of a card.
const wrapping = "wrapping"

// starter starts the driver of one card: yubikey.New, or the simulation.
type starter func(yubikey.Options) (*yubikey.Service, error)

// long digit runs are serials (also inside a reader name or an error of the driver): none is printed.
var digits = regexp.MustCompile(`[0-9]{6,}`)

func scrub(s string) string { return digits.ReplaceAllString(s, "<number>") }

type scrubbed struct{ w io.Writer }

func (s scrubbed) Write(p []byte) (int, error) {
	if _, err := io.WriteString(s.w, scrub(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// portPath is the name that sysfs gives a USB device.
var portPath = regexp.MustCompile(`^[0-9]+-[0-9]+(\.[0-9]+)*$`)

// card names one card of a run.
type card struct {
	serial uint32
	port   string
	reuse  bool // a key that is already in the slot is used
}

// label is the name of the i-th card in what the run says.
func label(i int) string { return "AB"[i : i+1] }

// distinct holds the names of the cards to what a run needs: one or two, each with a serial and a port, and no card named twice.
func distinct(cards []card) error {
	if len(cards) != 1 && len(cards) != 2 {
		return errors.New("one card or two; nothing was opened")
	}
	for _, c := range cards {
		if c.serial == 0 || !portPath.MatchString(c.port) {
			return errors.New("no serial or no port; nothing was opened")
		}
	}
	if len(cards) == 2 && (cards[0].serial == cards[1].serial || cards[0].port == cards[1].port) {
		return errors.New("the two cards have the same serial or the same port; nothing was opened")
	}
	return nil
}

// named is the cards from ATOOMTEST_SERIAL_A, ATOOMTEST_PORT_A, ATOOMTEST_REUSE_A and the same with B. A card needs BOTH its serial and
// its port: with no port the driver would open each YubiKey of the machine until one has the serial. B is left out as a whole, or not at all.
func named() ([]card, error) {
	var cards []card
	for i := range 2 {
		name := label(i)
		serial, port := os.Getenv("ATOOMTEST_SERIAL_"+name), os.Getenv("ATOOMTEST_PORT_"+name)
		reuse := os.Getenv("ATOOMTEST_REUSE_" + name)
		if i == 1 && serial == "" && port == "" && reuse == "" {
			break
		}
		n, err := strconv.ParseUint(serial, 10, 32)
		if err != nil || n == 0 {
			// The text of strconv would hold the value.
			return nil, fmt.Errorf("ATOOMTEST_SERIAL_%s must be the serial number of a test card; nothing was opened", name)
		}
		if !portPath.MatchString(port) {
			return nil, fmt.Errorf("ATOOMTEST_PORT_%s must be the USB port of that card, as 7-1; nothing was opened", name)
		}
		if reuse != "" && reuse != "1" {
			return nil, fmt.Errorf("ATOOMTEST_REUSE_%s must be 1 or unset; nothing was opened", name)
		}
		cards = append(cards, card{serial: uint32(n), port: port, reuse: reuse == "1"})
	}
	if err := distinct(cards); err != nil {
		return nil, err
	}
	return cards, nil
}

// meter counts and times the agreements of one call of key/pair.
type meter struct {
	by   []string
	took []time.Duration
}

// count puts the meter in front of an Agree.
func (m *meter) count(by string, agree pair.Agree) pair.Agree {
	return func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		start := time.Now()
		secret, err := agree(ctx, peer)
		m.took = append(m.took, time.Since(start))
		m.by = append(m.by, by)
		return secret, err
	}
}

// call runs one call of key/pair, says how long it and each of its agreements took, and holds it to the number of agreements, all of
// them by the pair that makes the call.
func (m *meter) call(t testing.TB, what, by string, want int, f func() error) error {
	t.Helper()
	m.by, m.took = nil, nil
	start := time.Now()
	err := f()
	whole := time.Since(start)
	each := make([]string, len(m.took))
	for i, d := range m.took {
		each[i] = fmt.Sprintf("%d ms", d.Milliseconds())
	}
	t.Logf("%s: agreements %d [%s], the whole call %d ms", what, len(m.took), strings.Join(each, ", "), whole.Milliseconds())
	if err != nil && !errors.Is(err, pair.ErrOpen) {
		t.Fatalf("%s: %s", what, scrub(err.Error()))
	}
	if len(m.by) != want {
		t.Fatalf("%s: %d agreements, not %d", what, len(m.by), want)
	}
	for _, b := range m.by {
		if b != by {
			t.Fatalf("%s: an agreement by %s, not by %s", what, b, by)
		}
	}
	return err
}

// party is a pair that seals and opens: its P-384 half is on a card or in software.
type party struct {
	name string
	own  *pair.Private
}

// newParty joins a P-384 half with an ML-KEM half from a new seed, which stays in memory alone.
func newParty(t testing.TB, m *meter, name string, p384 *ecdh.PublicKey, agree pair.Agree) party {
	t.Helper()
	seed := make([]byte, pair.SeedSize)
	defer clear(seed)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	own, err := pair.NewPrivate(seed, p384, m.count(name, agree))
	if err != nil {
		t.Fatalf("%s: the pair: %s", name, scrub(err.Error()))
	}
	return party{name: name, own: own}
}

// software is a pair whose P-384 half is in memory too.
func software(t testing.TB, m *meter, name string) party {
	t.Helper()
	key, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return newParty(t, m, name, key.PublicKey(), pair.Software(key))
}

// exchange has from seal a key for to, has to open it, and holds what must not open. stranger is a pair that took no part.
func exchange(ctx context.Context, t testing.TB, m *meter, from, to party, stranger *pair.Public) {
	t.Helper()
	way := from.name + " to " + to.name
	binding := []byte("paircards: " + way)
	key := make([]byte, 32)
	defer clear(key)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	var enc, sealed []byte
	if err := m.call(t, way+": seal", from.name, 1, func() (err error) {
		enc, sealed, err = from.own.SealTo(ctx, to.own.Public(), binding, key)
		return err
	}); err != nil {
		t.Fatalf("%s: seal: %s", way, scrub(err.Error()))
	}
	var got []byte
	defer func() { clear(got) }()
	if err := m.call(t, way+": open", to.name, 2, func() (err error) {
		got, err = to.own.OpenFrom(ctx, from.own.Public(), binding, enc, sealed)
		return err
	}); err != nil {
		t.Fatalf("%s: open: %s", way, scrub(err.Error()))
	}
	if !bytes.Equal(got, key) {
		t.Fatalf("%s: open: not what was sealed", way)
	}

	refused := func(what string, who party, maker *pair.Public, enc, sealed []byte) {
		t.Helper()
		var got []byte
		err := m.call(t, way+": "+what, who.name, 2, func() (err error) {
			got, err = who.own.OpenFrom(ctx, maker, binding, enc, sealed)
			return err
		})
		if !errors.Is(err, pair.ErrOpen) || got != nil {
			clear(got)
			t.Fatalf("%s: %s: it opened", way, what)
		}
		t.Logf("%s: %s: refused", way, what)
	}
	changed := func(b []byte) []byte {
		c := bytes.Clone(b)
		c[0] ^= 1
		return c
	}
	refused("another maker named", to, stranger, enc, sealed)
	// A pair that seals for itself has no places to change.
	if from.own != to.own {
		refused("maker and recipient changed places", from, to.own.Public(), enc, sealed)
	}
	refused("one octet of the encapsulated ciphertext changed", to, from.own.Public(), changed(enc), sealed)
	refused("one octet of the sealed key changed", to, from.own.Public(), enc, changed(sealed))
	firstEnc, firstSealed, err := to.own.Public().Seal(binding, key)
	if err != nil {
		t.Fatalf("%s: the first form: %s", way, scrub(err.Error()))
	}
	refused("a key of the first form", to, from.own.Public(), firstEnc, firstSealed)
}

// p384Of is the public P-384 half that the driver serves, out of its SPKI.
func p384Of(t testing.TB, spki []byte) *ecdh.PublicKey {
	t.Helper()
	parsed, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		t.Fatal("not an elliptic-curve key")
	}
	point, err := key.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	return point
}

// pairCards is the body: the cards, checked all of them first, then one key each, then the exchanges.
func pairCards(t testing.TB, starts []starter, cards []card) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	t.Cleanup(cancel)
	if err := distinct(cards); err != nil {
		t.Fatal(err.Error())
	}
	if len(starts) != len(cards) {
		t.Fatal("not one driver for each card; nothing was opened")
	}
	slot := slotplan.Reference[wrapping]
	logger := slog.New(slog.NewTextHandler(scrubbed{os.Stdout}, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if len(groups) == 0 && a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))

	svcs := make([]*yubikey.Service, len(cards))
	states := make([]string, len(cards))
	for i, c := range cards {
		name := "card " + label(i)
		svc, err := starts[i](yubikey.Options{
			AllowFactoryDefaults: true, Serial: c.serial, PortPath: c.port, Logger: logger.With("card", label(i)),
			Purposes: []purpose.Declaration{{Name: wrapping, Algorithm: yubikey.ECDHP384, Operations: []purpose.Operation{purpose.Agree}, Slot: slot}},
			// Describe only reads; every call that changes the card is refused.
			Card: &yubikey.CardOptions{Allow: func(_ context.Context, c yubikey.CardCall) error {
				if c.Verb != "Describe" {
					return errors.New("this run only reads the state of the card")
				}
				return nil
			}},
		})
		if err != nil {
			t.Fatalf("%s: the driver refuses it (no PIN sent, nothing written): %s", name, scrub(err.Error()))
		}
		svcs[i] = svc
		states[i] = "slot " + slot + " not looked at; nothing written"
		t.Cleanup(func() {
			if err := svc.Close(); err != nil {
				t.Errorf("%s: close: %s", name, scrub(err.Error()))
			}
			t.Logf("%s: the driver is closed: the login is ended and the USB interface is free", name)
		})
		// The state of the card at the end, however the run ends.
		t.Cleanup(func() {
			end, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			unlocker := svc.Unlocker()
			login := "PIN state not read"
			if err := unlocker.Lock(end); err != nil {
				login = "LOCK FAILED (" + scrub(err.Error()) + ")"
			} else if st, err := unlocker.Status(end); err == nil && st.Locked && st.TriesKnown {
				login = fmt.Sprintf("logged out, PIN attempts left %d", st.TriesLeft)
			}
			t.Logf("state of %s: %s; %s; PIN, PUK and management key not changed; no reset of the applet", name, states[i], login)
		})
	}

	// All cards are checked before a PIN is sent and before anything is written.
	for i, c := range cards {
		name, svc := "card "+label(i), svcs[i]
		setup, err := svc.CardSetup()
		if err != nil {
			t.Fatalf("%s: %s", name, scrub(err.Error()))
		}
		d, err := setup.Describe(ctx)
		if err != nil {
			t.Fatalf("%s: the state cannot be read (no PIN sent, nothing written): %s", name, scrub(err.Error()))
		}
		t.Logf("%s: firmware %s; PIN attempts %d; management key %s", name, d.Firmware, d.PIN.TriesLeft, d.ManagementKey.Algorithm)
		if d.PIN.TriesLeft != factoryTries {
			t.Fatalf("%s: the PIN counter is not full (%d of %d): no PIN sent, nothing written", name, d.PIN.TriesLeft, factoryTries)
		}
		if d.PIN.Factory == yubikey.CardNo || d.ManagementKey.Factory == yubikey.CardNo {
			t.Fatalf("%s: it says that its PIN or its management key is not the factory one: no PIN sent, nothing written", name)
		}
		// What the driver asks of the management key before it makes a key: a later card must not fail it after an earlier one is written.
		if d.ManagementKey.Factory != yubikey.CardYes || d.ManagementKey.Algorithm != "AES-192" || d.ManagementKey.Touch == yubikey.CardYes {
			t.Fatalf("%s: the management key is not known to be the factory one, without touch: no PIN sent, nothing written", name)
		}
		held := yubikey.CardNotReported
		for _, s := range d.Slots {
			if s.Key == yubikey.CardYes {
				t.Logf("%s: before: slot %s holds a key (%s)", name, s.Slot, s.Algorithm)
			}
			if s.Slot == slot {
				held = s.Key
			}
		}
		accepted := len(svc.Present()) == 1
		switch {
		case held == yubikey.CardNo && !accepted:
			t.Logf("%s: slot %s: empty", name, slot)
			states[i] = "slot " + slot + " is empty; nothing written"
		case held == yubikey.CardYes && accepted && c.reuse:
			t.Logf("%s: slot %s: holds a key that the driver accepts; it is used, not replaced", name, slot)
			states[i] = "slot " + slot + " keeps the key it had; nothing written"
		case held == yubikey.CardYes:
			states[i] = "slot " + slot + " keeps the key it had; nothing written"
			t.Fatalf("%s: slot %s is taken and its reuse was not asked for, or the driver does not take the key: no PIN sent, nothing written to any card", name, slot)
		default:
			t.Fatalf("%s: whether slot %s is empty is not known: no PIN sent, nothing written", name, slot)
		}
	}

	// Unlock every card before a key is made on any: a card whose PIN is not the factory one leaves all without a new key.
	for i, svc := range svcs {
		if err := svc.Unlocker().Unlock(ctx, []byte(factoryPIN), yubikey.PINHoldSession); err != nil {
			t.Fatalf("card %s: unlock with the factory PIN (nothing written): %s", label(i), scrub(err.Error()))
		}
		t.Logf("card %s: unlocked with the factory PIN", label(i))
	}

	m := &meter{}
	parties := make([]party, len(svcs))
	for i, svc := range svcs {
		name := "card " + label(i)
		start := time.Now()
		ens, err := svc.Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: wrapping, Algorithm: yubikey.ECDHP384}))
		if err != nil {
			states[i] = "slot " + slot + ": making the key failed; it may hold a new key"
			t.Fatalf("%s: Ensure: %s", name, scrub(err.Error()))
		}
		if ens.Msg.GetCreated() {
			t.Logf("%s: key made in slot %s (ECDH-P384, PIN once, touch never): %d ms", name, slot, time.Since(start).Milliseconds())
			states[i] = "slot " + slot + " holds a NEW key made by this run (kept)"
		}
		parties[i] = newParty(t, m, label(i), p384Of(t, ens.Msg.GetSpkiDer()), func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
			r, err := svc.Ecdh(ctx, connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: wrapping, PeerPublic: peer.Bytes()}))
			if err != nil {
				return nil, err
			}
			return r.Msg.GetSharedSecret(), nil
		})
	}

	soft := software(t, m, "software")
	stranger := software(t, m, "stranger").own.Public()
	for _, p := range parties {
		exchange(ctx, t, m, p, p, stranger)
		exchange(ctx, t, m, p, soft, stranger)
		exchange(ctx, t, m, soft, p, stranger)
	}
	if len(parties) == 2 {
		exchange(ctx, t, m, parties[0], parties[1], stranger)
		exchange(ctx, t, m, parties[1], parties[0], stranger)
	}
	t.Logf("all steps done with %d card(s)", len(parties))
}
