package yubikey

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/key/pivattest"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid/usbccidtest"
	"atoom.id/key/yubikey/internal/piv"
)

// sent are the headers of the commands the card got, GET RESPONSE left out: how often it comes depends on the lengths of the answers.
func (p *tap) sent(t *testing.T) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, a := range p.apdus {
		if a[1] == 0xC0 {
			if !bytes.Equal(a, []byte{0, 0xC0, 0, 0, 0}) {
				t.Errorf("a GET RESPONSE of another shape: %x", a)
			}
			continue
		}
		out = append(out, fmt.Sprintf("%x", a[:4]))
	}
	return out
}

func (w *world) deps() deps {
	return deps{bus: w.bus, verifier: w.ver, clock: w.clock, transfer: 20 * time.Second, now: w.clock.Now}
}

func (w *world) openCard(t *testing.T, o CardHandleOptions) *CardHandle {
	t.Helper()
	h, err := openCard(context.Background(), o, w.deps())
	if err != nil {
		t.Fatalf("OpenCard: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func look(t *testing.T, h *CardHandle) *CardLook {
	t.Helper()
	l, err := h.Look(context.Background())
	if err != nil {
		t.Fatalf("Look: %v", err)
	}
	return l
}

func seenAt(t *testing.T, l *CardLook, s Slot) SlotSeen {
	t.Helper()
	for _, seen := range l.List.Slots {
		if seen.Slot == s {
			return seen
		}
	}
	t.Fatalf("no slot %s in the list", s)
	return SlotSeen{}
}

// tlvOf is one data object, for the public keys a test puts on a card.
func tlvOf(tag byte, v []byte) []byte {
	switch n := len(v); {
	case n < 0x80:
		return append([]byte{tag, byte(n)}, v...)
	case n < 0x100:
		return append([]byte{tag, 0x81, byte(n)}, v...)
	default:
		return append(binary.BigEndian.AppendUint16([]byte{tag, 0x82}, uint16(n)), v...) //nolint:gosec // a test's short value
	}
}

// otherKeys are public keys of every kind that a look shows, as the card gives them inside tag 04.
func otherKeys(t *testing.T) map[Slot]struct {
	kind   byte
	public []byte
	key    crypto.PublicKey
} {
	t.Helper()
	type k = struct {
		kind   byte
		public []byte
		key    crypto.PublicKey
	}
	out := map[Slot]k{}
	for slot, x := range map[Slot]struct {
		kind  byte
		curve elliptic.Curve
	}{0x9A: {piv.AlgECCP256, elliptic.P256()}, 0x9C: {piv.AlgECCP384, elliptic.P384()}} {
		priv, err := ecdsa.GenerateKey(x.curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		point, err := priv.PublicKey.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		out[slot] = k{x.kind, tlvOf(0x86, point), &priv.PublicKey}
	}
	for slot, x := range map[Slot]struct {
		kind byte
		bits int
	}{0x9D: {piv.AlgRSA2048, 2048}, 0x9E: {piv.AlgRSA3072, 3072}} {
		priv, err := rsa.GenerateKey(rand.Reader, x.bits)
		if err != nil {
			t.Fatal(err)
		}
		public := append(tlvOf(0x81, priv.N.Bytes()), tlvOf(0x82, []byte{1, 0, 1})...)
		out[slot] = k{x.kind, public, &priv.PublicKey}
	}
	ed, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	out[0x82] = k{piv.AlgEd25519, tlvOf(0x86, ed), ed}
	x, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	out[0x95] = k{piv.AlgX25519, tlvOf(0x86, x.PublicKey().Bytes()), x.PublicKey()}
	return out
}

func TestLookShowsEveryKindOfKey(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	keys := otherKeys(t)
	for slot, k := range keys {
		c.card.PutShownKey(byte(slot), pivtest.Shown{Algorithm: k.kind, PIN: pivtest.PINOnce, Touch: pivtest.TouchNever, Origin: 2, Public: k.public})
	}
	l := look(t, w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial}))

	if l.List.Serial != pivtest.DefaultSerial || l.Firmware != (pivattest.Version{Major: 5, Minor: 8, Patch: 0}) {
		t.Errorf("serial %d, firmware %v", l.List.Serial, l.Firmware)
	}
	if !bytes.Equal(l.F9Certificate, w.pki.F9.Raw) || l.F9Absent {
		t.Errorf("f9: %d bytes, absent %t", len(l.F9Certificate), l.F9Absent)
	}
	if want := (Tries{Total: 3, Left: 3, Known: true}); l.PINTries != want || l.PUKTries != want {
		t.Errorf("tries %+v %+v", l.PINTries, l.PUKTries)
	}
	for i, ref := range piv.KeySlots() {
		s := l.List.Slots[i]
		k, held := keys[Slot(ref)]
		if !held {
			if want := (SlotSeen{Slot: Slot(ref), Key: AnswerNo}); s != want {
				t.Errorf("empty slot %s: %+v", Slot(ref), s)
			}
			continue
		}
		if want := (SlotSeen{Slot: Slot(ref), Key: AnswerYes, Kind: k.kind, Public: sha256.Sum256(k.public), PublicGiven: true}); s != want {
			t.Errorf("slot %s: %+v", s.Slot, s)
		}
		got, err := x509.ParsePKIXPublicKey(l.PublicKeys[s.Slot])
		if err != nil {
			t.Errorf("slot %s: public key: %v", s.Slot, err)
		} else if !got.(interface{ Equal(crypto.PublicKey) bool }).Equal(k.key) {
			t.Errorf("slot %s: another public key", s.Slot)
		}
	}
	if len(l.PublicKeys) != len(keys) {
		t.Errorf("%d public keys, want %d", len(l.PublicKeys), len(keys))
	}
}

// A key of which the card gives no public key, or one that cannot be read, is a key all the same, and is not shown.
func TestLookAtAKeyThatCannotBeShown(t *testing.T) {
	w := newWorld(t)
	c := w.addCard(pivtest.Options{}, attestAs{})
	shown := map[Slot]pivtest.Shown{
		// No tag 04; bytes that are not a whole object; a modulus of one byte; an algorithm nobody knows.
		0x9A: {Algorithm: piv.AlgRSA2048},
		0x9C: {Algorithm: piv.AlgECCP256, Public: []byte{0x86, 0x05, 1, 2}},
		0x9D: {Algorithm: piv.AlgRSA2048, Public: append(tlvOf(0x81, []byte{1}), 0x82, 1, 3)},
		0x9E: {Algorithm: 0x42, Public: tlvOf(0x86, []byte{1})},
		// Not a point, and two keys that are too short.
		0x82: {Algorithm: piv.AlgECCP384, Public: tlvOf(0x86, []byte{4, 1, 2})},
		0x83: {Algorithm: piv.AlgEd25519, Public: tlvOf(0x86, make([]byte, 31))},
		0x84: {Algorithm: piv.AlgX25519, Public: tlvOf(0x86, make([]byte, 31))},
		// An even exponent, the exponent 1, and one of more than 31 bits.
		0x85: {Algorithm: piv.AlgRSA2048, Public: append(tlvOf(0x81, bytes.Repeat([]byte{0xFF}, 256)), 0x82, 1, 2)},
		0x86: {Algorithm: piv.AlgRSA2048, Public: append(tlvOf(0x81, bytes.Repeat([]byte{0xFF}, 256)), 0x82, 1, 1)},
		0x87: {Algorithm: piv.AlgRSA2048, Public: append(tlvOf(0x81, bytes.Repeat([]byte{0xFF}, 256)), 0x82, 5, 1, 0, 0, 0, 1)},
	}
	for slot, s := range shown {
		c.card.PutShownKey(byte(slot), s)
	}
	l := look(t, w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial}))
	for slot, s := range shown {
		got := seenAt(t, l, slot)
		want := SlotSeen{Slot: slot, Key: AnswerYes, Kind: s.Algorithm, PublicGiven: s.Public != nil}
		if s.Public != nil {
			want.Public = sha256.Sum256(s.Public)
		}
		if got != want {
			t.Errorf("slot %s: %+v, want %+v", slot, got, want)
		}
	}
	if len(l.PublicKeys) != 0 {
		t.Errorf("shown: %v", l.PublicKeys)
	}
}

// Whatever a card answers for one slot, that slot is unclear and no other: never empty.
func TestLookSaysUnclearAndNeverEmpty(t *testing.T) {
	answers := map[string][]byte{
		"a strange status word":         {0x6F, 0x00},
		"the security status":           {0x69, 0x82},
		"an answer that cannot be read": {0x01, 0x05, 0x11, 0x90, 0x00},
		"an empty answer":               {0x90, 0x00},
		"not found, as 6A82":            {0x6A, 0x82},
		"an object said twice":          {0x01, 0x01, 0x11, 0x01, 0x01, 0x14, 0x90, 0x00},
	}
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	for name, answer := range answers {
		for _, ref := range piv.KeySlots() {
			p.answer = func(a []byte) []byte {
				if a[1] == 0xF7 && a[3] == ref {
					return answer
				}
				return nil
			}
			for _, s := range look(t, h).List.Slots {
				want := AnswerNo
				if s.Slot == Slot(ref) {
					want = AnswerUnclear
				}
				if s.Key != want || s.Kind != 0 || s.PublicGiven {
					t.Fatalf("%s for slot %s: slot %s is %s (%+v)", name, Slot(ref), s.Slot, s.Key, s)
				}
			}
		}
	}
}

// A card before firmware 5.3 has no GET METADATA: it is not sent one, and everything that it would say is unclear or not known, whatever
// word it would answer.
func TestLookAtACardWithoutGetMetadata(t *testing.T) {
	for _, answer := range [][]byte{{0x6A, 0x88}, {0x6A, 0x82}} {
		w := newWorld(t)
		_, p := w.addTapped(pivtest.Options{Firmware: [3]byte{5, 2, 6}})
		p.answer = func(a []byte) []byte {
			if a[1] == 0xF7 {
				return answer
			}
			return nil
		}
		l := look(t, w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial}))
		if l.Firmware != (pivattest.Version{Major: 5, Minor: 2, Patch: 6}) || l.PINTries != (Tries{}) || l.PUKTries != (Tries{}) {
			t.Errorf("%x: firmware %v, tries %+v %+v", answer, l.Firmware, l.PINTries, l.PUKTries)
		}
		for i, s := range l.List.Slots {
			if s.Key != AnswerUnclear || s.Slot != Slot(piv.KeySlots()[i]) {
				t.Errorf("%x: slot %s is %s", answer, s.Slot, s.Key)
			}
		}
		if l.List.Clear() {
			t.Errorf("%x: the list is called clear", answer)
		}
		for _, cmd := range p.sent(t) {
			if strings.HasPrefix(cmd, "00f7") {
				t.Errorf("%x: GET METADATA was sent: %s", answer, cmd)
			}
		}
	}
	// From 5.3.0 it is asked.
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{Firmware: [3]byte{5, 3, 0}})
	if l := look(t, w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})); !l.List.Clear() || !slices.Contains(p.sent(t), "00f7009a") {
		t.Errorf("firmware 5.3.0: %+v", l.List)
	}
}

// A card that gives the serial 0 is refused, by port too: a handle that holds no serial would take any card at its next search.
func TestACardWithoutASerialIsRefused(t *testing.T) {
	w := newWorld(t)
	c, p := w.addTapped(pivtest.Options{})
	p.answer = func(a []byte) []byte {
		if a[1] == 0xF8 {
			return []byte{0, 0, 0, 0, 0x90, 0x00}
		}
		return nil
	}
	h, err := openCard(context.Background(), CardHandleOptions{PortPath: c.cand.PortPath}, w.deps())
	if h != nil || !errors.Is(err, ErrNoSerial) {
		t.Errorf("OpenCard: %v", err)
	}
}

// A card that answers no more as it did, after the last slot, has not been looked at: PIV no longer selected would read as empty slots.
func TestLookFailsWhenTheCardChangesUnderIt(t *testing.T) {
	for name, answer := range map[string][]byte{"a status word": {0x6A, 0x82}, "another serial": {0, 0, 0, 7, 0x90, 0x00}} {
		w := newWorld(t)
		_, p := w.addTapped(pivtest.Options{})
		h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
		gone := false
		p.answer = func(a []byte) []byte {
			gone = gone || (a[1] == 0xF7 && a[3] == 0x9C)
			if gone && (a[1] == 0xF8 || (name == "a status word" && a[1] == 0xF7)) {
				return answer
			}
			return nil
		}
		l, err := h.Look(context.Background())
		if l != nil || !errors.Is(err, ErrCardGone) {
			t.Errorf("%s: %v, %v", name, l, err)
		}
		if h.sess != nil {
			t.Errorf("%s: the session is kept", name)
		}
		p.answer = nil
		look(t, h)
	}
}

// An error that is not the card's answer ends the session, also one that leaves the reader usable.
func TestAFailureOfACommandEndsTheSession(t *testing.T) {
	w := newWorld(t)
	c, p := w.addTapped(pivtest.Options{})
	c.dev = usbccidtest.NewDevice(w.clock, p, usbccidtest.Spec{VendorID: VendorYubico, ProductID: productYubiKey5, ShortAPDU: true})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	for _, ins := range []byte{0xCB, 0xF7, 0xF9, 0xF8} {
		p.answer = func(a []byte) []byte {
			if a[1] == ins && (ins != 0xF7 || a[3] == 0x9C) {
				return make([]byte, 400)
			}
			return nil
		}
		var err error
		if ins == 0xF9 {
			_, err = h.ReadAttestation(context.Background(), 0x9A)
		} else {
			_, err = h.Look(context.Background())
		}
		if !errors.Is(err, ErrCardGone) || h.sess != nil {
			t.Errorf("%02x: %v, session kept %t", ins, err, h.sess != nil)
		}
		p.answer = nil
		searches := w.bus.lists
		look(t, h)
		if w.bus.lists != searches+1 {
			t.Errorf("%02x: the card was not found again", ins)
		}
	}
}

// A transport that fails inside the slots fails the call.
func TestLookFailsWhenTheCardGoesAtASlot(t *testing.T) {
	w := newWorld(t)
	cut := &cutter{}
	w.bus.cut = cut
	w.addCard(pivtest.Options{}, attestAs{})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	n := 0
	cut.Arm(func(ins byte) bool {
		if ins == 0xF7 {
			n++
		}
		return n == 5 // the PIN, the PUK, then the third slot
	}, false)
	if l, err := h.Look(context.Background()); l != nil || !errors.Is(err, ErrCardGone) {
		t.Errorf("%v, %v", l, err)
	}
	cut.Disarm()
	cut.Insert()
}

func TestAListIsClearOnlyWithASerialAndNoUnclearSlot(t *testing.T) {
	l := CardList{Serial: 1}
	if l.Clear() {
		t.Error("unclear slots")
	}
	for i := range l.Slots {
		l.Slots[i].Key = AnswerNo
	}
	l.Slots[3].Key = AnswerYes
	if !l.Clear() {
		t.Error("a clear list")
	}
	l.Serial = 0
	if l.Clear() {
		t.Error("no serial")
	}
	l.Serial, l.Slots[23].Key = 1, AnswerUnclear
	if l.Clear() {
		t.Error("the last slot unclear")
	}
}

func TestTheZeroHandle(t *testing.T) {
	done := make(chan error, 1)
	go func() {
		var h CardHandle
		_, err := h.Look(context.Background())
		if cerr := h.Close(); cerr != nil {
			err = cerr
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCardGone) {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the zero handle hangs")
	}
}

// A count of tries with more left than in total makes no sense and is not given.
func TestTriesThatMakeNoSense(t *testing.T) {
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{})
	p.answer = func(a []byte) []byte {
		if a[1] == 0xF7 && a[3] == 0x80 {
			return []byte{6, 2, 3, 200, 0x90, 0}
		}
		if a[1] == 0xF7 && a[3] == 0x81 {
			return []byte{6, 2, 0, 0, 0x90, 0}
		}
		return nil
	}
	l := look(t, w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial}))
	if l.PINTries != (Tries{}) || l.PUKTries != (Tries{}) {
		t.Errorf("%+v %+v", l.PINTries, l.PUKTries)
	}
}

// f9 that broke off with "not found" is not a card without f9.
func TestF9ThatBrokeOffIsNotAbsent(t *testing.T) {
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	p.breakOff(piv.SWNotFound, func(a []byte) bool { return a[1] == 0xCB })
	if l := look(t, h); l.F9Absent || l.F9Certificate != nil {
		t.Errorf("absent %t, %d bytes", l.F9Absent, len(l.F9Certificate))
	}
}

// A card without an attestation certificate is served, and "no certificate" is told apart from "did not say".
func TestLookAtACardWithoutF9(t *testing.T) {
	w := newWorld(t)
	c, p := w.addTapped(pivtest.Options{})
	c.card.PutObject(pivtest.ObjectAttestation, nil)
	if _, err := w.start(Options{Purposes: strictDecls()}); err == nil {
		t.Fatal("the driver took a card with no attestation certificate")
	}
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	if l := look(t, h); !l.F9Absent || l.F9Certificate != nil {
		t.Errorf("no f9: absent %t, %d bytes", l.F9Absent, len(l.F9Certificate))
	}
	for name, answer := range map[string][]byte{"a status word": {0x6F, 0x00}, "no certificate object": {0x53, 0x00, 0x90, 0x00}} {
		p.answer = func(a []byte) []byte {
			if a[1] == 0xCB {
				return answer
			}
			return nil
		}
		if l := look(t, h); l.F9Absent || l.F9Certificate != nil {
			t.Errorf("%s: absent %t, %d bytes", name, l.F9Absent, len(l.F9Certificate))
		}
	}
}

// The attestation of a key that the card made verifies against the vendor, and a slot with none says so.
func TestReadAttestation(t *testing.T) {
	w := newWorld(t)
	c, p := w.addTapped(pivtest.Options{})
	s, err := w.start(Options{Purposes: strictDecls(), AllowFactoryDefaults: true})
	if err != nil {
		t.Fatal(err)
	}
	r := serve(t, s, false)
	made := r.ensure(t, "sign", ES384)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	l := look(t, h)
	var slot Slot
	for _, seen := range l.List.Slots {
		if seen.Key == AnswerYes {
			slot = seen.Slot
		}
	}
	der, err := h.ReadAttestation(context.Background(), slot)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := w.ver.VerifyDER(der, l.F9Certificate)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(ev.PublicKey)
	if err != nil || !bytes.Equal(spki, made.SpkiDer) || !bytes.Equal(spki, l.PublicKeys[slot]) {
		t.Errorf("the attested key is not the key of the slot: %v", err)
	}

	empty := Slot(0x95)
	if _, err := h.ReadAttestation(context.Background(), empty); !errors.Is(err, ErrNoAttestation) || !strings.Contains(err.Error(), "6A") {
		t.Errorf("an empty slot: %v", err) // the error says the card's word
	}
	c.card.PutShownKey(0x95, pivtest.Shown{Algorithm: piv.AlgRSA2048, Origin: 2})
	if _, err := h.ReadAttestation(context.Background(), empty); !errors.Is(err, ErrNoAttestation) {
		t.Errorf("an imported key: %v", err)
	}
	p.answer = func(a []byte) []byte {
		if a[1] == 0xF9 {
			return []byte{0x90, 0x00}
		}
		return nil
	}
	if _, err := h.ReadAttestation(context.Background(), slot); !errors.Is(err, ErrNoAttestation) {
		t.Errorf("an empty certificate: %v", err)
	}
	// An answer that goes on past any certificate: neither "no attestation" nor a card that is gone.
	p.answer = func(a []byte) []byte {
		if a[1] == 0xF9 || a[1] == 0xC0 {
			return append(make([]byte, 255), 0x61, 0x00)
		}
		return nil
	}
	if _, err := h.ReadAttestation(context.Background(), slot); !errors.Is(err, ErrUnreadableAnswer) || errors.Is(err, ErrCardGone) {
		t.Errorf("an answer without end: %v", err)
	}
	p.answer = nil

	n := len(p.sent(t))
	for _, bad := range []Slot{0, 0xF9, 0x80, 0x9B, 0x81, 0x96} {
		if _, err := h.ReadAttestation(context.Background(), bad); !errors.Is(err, ErrNotKeySlot) {
			t.Errorf("slot %s: %v", bad, err)
		}
	}
	if len(p.sent(t)) != n {
		t.Errorf("sent for a slot that is none: %v", p.sent(t)[n:])
	}
}

// Every command that a handle sends, in order. Not one of them changes a card or spends a try.
func TestTheHandleSendsNothingButReads(t *testing.T) {
	w := newWorld(t)
	c, p := w.addTapped(pivtest.Options{})
	c.card.PutShownKey(0x9A, pivtest.Shown{Algorithm: piv.AlgECCP256, Origin: 2})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	look(t, h)
	for _, ref := range piv.KeySlots() {
		_, _ = h.ReadAttestation(context.Background(), Slot(ref))
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	want := []string{"00a40400", "00f80000", "00fd0000", // OpenCard: SELECT, GET SERIAL, GET VERSION
		"00cb3fff", "00f70080", "00f70081"} // Look: the attestation certificate, the PIN, the PUK
	for _, ref := range piv.KeySlots() {
		want = append(want, fmt.Sprintf("00f700%02x", ref))
	}
	want = append(want, "00f80000") // Look: GET SERIAL once more
	for _, ref := range piv.KeySlots() {
		want = append(want, fmt.Sprintf("00f9%02x00", ref))
	}
	if got := p.sent(t); !slices.Equal(got, want) {
		t.Errorf("sent\n%v\nwant\n%v", got, want)
	}
	for _, a := range p.apdus {
		if a[1] == 0xCB && !bytes.Equal(a, []byte{0, 0xCB, 0x3F, 0xFF, 5, 0x5C, 3, 0x5F, 0xFF, 0x01, 0}) {
			t.Errorf("GET DATA of another object: %x", a)
		}
		if a[1] == 0xF7 && len(a) != 5 {
			t.Errorf("GET METADATA with data: %x", a)
		}
	}
	pin, _ := c.card.PINTries()
	puk, _ := c.card.PUKTries()
	if pin != 3 || puk != 3 {
		t.Errorf("tries %d %d", pin, puk)
	}
	pivtest.RequireNoForbidden(t, c.card)
}

// With a port only the card in it is opened. With a serial alone the other cards get SELECT and GET SERIAL and nothing else.
func TestOpenCardServesOneCard(t *testing.T) {
	w := newWorld(t)
	a, pa := w.addTapped(pivtest.Options{Serial: 1111})
	b, pb := w.addTapped(pivtest.Options{Serial: 2222})

	for _, o := range []CardHandleOptions{{PortPath: b.cand.PortPath}, {PortPath: b.cand.PortPath, Serial: 2222}} {
		h := w.openCard(t, o)
		if l := look(t, h); l.List.Serial != 2222 {
			t.Errorf("%+v: serial %d", o, l.List.Serial)
		}
		_ = h.Close()
	}
	if _, err := openCard(context.Background(), CardHandleOptions{PortPath: b.cand.PortPath, Serial: 1111}, w.deps()); !errors.Is(err, ErrNoCard) {
		t.Errorf("a port with another card: %v", err)
	}
	if got := pa.sent(t); len(got) != 0 {
		t.Errorf("the card in another port got %v", got)
	}
	_ = a

	pb.apdus = nil
	h := w.openCard(t, CardHandleOptions{Serial: 2222})
	if got, want := pa.sent(t), []string{"00a40400", "00f80000"}; !slices.Equal(got, want) {
		t.Errorf("the other card got %v, want %v", got, want)
	}
	look(t, h)
	if got := pa.sent(t); len(got) != 2 {
		t.Errorf("a look reached the other card: %v", got)
	}
}

func TestOpenCardRefusals(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	if _, err := openCard(ctx, CardHandleOptions{}, w.deps()); !errors.Is(err, ErrCardNotNamed) || w.bus.lists != 0 {
		t.Errorf("no name: %v, %d searches", err, w.bus.lists)
	}
	c, p := w.addTapped(pivtest.Options{})
	p.answer = func(a []byte) []byte {
		if a[1] == 0xA4 {
			return []byte{0x6A, 0x82}
		}
		return nil
	}
	if _, err := openCard(ctx, CardHandleOptions{PortPath: c.cand.PortPath}, w.deps()); !errors.Is(err, ErrNoPIV) {
		t.Errorf("a card without PIV in the port: %v", err)
	}
	for sw, none := range map[uint16]bool{0x6999: true, 0x6D00: true, 0x6B00: true, 0x6F00: false, 0x6985: false, 0x6982: false} {
		p.answer = func(a []byte) []byte {
			if a[1] == 0xA4 {
				return []byte{byte(sw >> 8), byte(sw & 0xFF)}
			}
			return nil
		}
		if _, err := openCard(ctx, CardHandleOptions{PortPath: c.cand.PortPath}, w.deps()); errors.Is(err, ErrNoPIV) != none || err == nil {
			t.Errorf("SELECT answers %04X: %v", sw, err)
		}
	}
	p.answer = func(a []byte) []byte {
		if a[1] == 0xA4 {
			return []byte{0x6A, 0x82}
		}
		return nil
	}
	// By serial nothing says that the card without PIV is the one that was named.
	if _, err := openCard(ctx, CardHandleOptions{Serial: pivtest.DefaultSerial}, w.deps()); !errors.Is(err, ErrNoCard) || errors.Is(err, ErrNoPIV) {
		t.Errorf("a card without PIV, by serial: %v", err)
	}
	p.answer = nil

	s, err := w.start(Options{Purposes: strictDecls()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openCard(ctx, CardHandleOptions{Serial: pivtest.DefaultSerial}, w.deps()); !errors.Is(err, ErrInterfaceBusy) {
		t.Errorf("a card that the driver holds: %v", err)
	}
	_ = s.Close()

	ended, cancel := context.WithCancel(ctx)
	cancel()
	n := len(p.sent(t))
	if _, err := openCard(ended, CardHandleOptions{Serial: pivtest.DefaultSerial}, w.deps()); !errors.Is(err, context.Canceled) || len(p.sent(t)) != n {
		t.Errorf("a caller that has gone: %v", err)
	}
	// The caller goes while the search is at the first card: the next one is not opened.
	_, second := w.addTapped(pivtest.Options{Serial: 2222})
	during, cancel := context.WithCancel(ctx)
	p.answer = func([]byte) []byte { cancel(); return nil }
	if _, err := openCard(during, CardHandleOptions{Serial: 2222}, w.deps()); !errors.Is(err, context.Canceled) {
		t.Errorf("a caller that goes during the search: %v", err)
	}
	if got := second.sent(t); len(got) != 0 {
		t.Errorf("a card was opened for a caller that had gone: %v", got)
	}
}

func TestLookStopsForACallerThatGoes(t *testing.T) {
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	for _, at := range []byte{0x80, 0x9A, 0x8A, 0x95} {
		ctx, cancel := context.WithCancel(context.Background())
		var last byte
		p.answer = func(a []byte) []byte {
			if a[1] == 0xF7 {
				last = a[3]
				if last == at {
					cancel()
				}
			}
			return nil
		}
		l, err := h.Look(ctx)
		if l != nil || !errors.Is(err, context.Canceled) || last != at {
			t.Errorf("cancel at %02x: %v, %v, last %02x", at, l, err, last)
		}
		if _, err := h.ReadAttestation(ctx, 0x9A); !errors.Is(err, context.Canceled) {
			t.Errorf("ReadAttestation of a caller that has gone: %v", err)
		}
	}
	p.answer = nil
	look(t, h)

	// A caller that waits for the card goes too.
	h.token <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := h.Look(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for the card: %v", err)
	}
	<-h.token
}

// A card that is pulled out fails the call, with no partial result. The handle finds the same serial again, and no other card.
func TestTheHandleAndACardThatIsPulledOut(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	cut := &cutter{}
	w.bus.cut = cut
	c := w.addCard(pivtest.Options{}, attestAs{})
	h := w.openCard(t, CardHandleOptions{PortPath: c.cand.PortPath})
	for _, ins := range []byte{0xCB, 0xF7, 0xF9} {
		look(t, h)
		cut.Arm(func(got byte) bool { return got == ins }, false)
		var err error
		if ins == 0xF9 {
			_, err = h.ReadAttestation(ctx, 0x9A)
		} else {
			var l *CardLook
			if l, err = h.Look(ctx); l != nil {
				t.Errorf("pulled at %02x: a partial result", ins)
			}
		}
		if !errors.Is(err, ErrCardGone) {
			t.Errorf("pulled at %02x: %v", ins, err)
		}
		cut.Disarm()
		cut.Insert()
	}
	look(t, h)

	// Another card in the same port is not the card of the handle, although it was opened by the port.
	cut.Arm(func(byte) bool { return true }, false)
	_, _ = h.Look(ctx)
	cut.Disarm()
	cut.Insert()
	other := w.addCard(pivtest.Options{Serial: 2222}, attestAs{})
	w.bus.mu.Lock()
	other.cand.PortPath = c.cand.PortPath
	w.bus.cards = []*fakeCard{other}
	w.bus.mu.Unlock()
	if _, err := h.Look(ctx); !errors.Is(err, ErrCardGone) || !errors.Is(err, ErrNoCard) {
		t.Errorf("another card in the port: %v", err)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	searches := w.bus.lists
	if _, err := h.Look(ctx); !errors.Is(err, ErrCardGone) || w.bus.lists != searches {
		t.Errorf("a closed handle: %v", err)
	}
}

func TestSlotAndAnswerAsText(t *testing.T) {
	if got := fmt.Sprint(Slot(0x9A), " ", AnswerYes, " ", AnswerNo, " ", AnswerUnclear, " ", Answer(9)); got != "9a yes no unclear unclear" {
		t.Error(got)
	}
	var s SlotSeen
	if s.Key != AnswerUnclear {
		t.Error("the zero slot is not unclear")
	}
}
