package yubikey

// A status word that breaks off an answer which the card had begun (61xx, then the word) says nothing of what the command found. These
// tests have the card break an answer off where the driver would otherwise act on the word.

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/purpose"
	"atoom.id/key/usbccid/usbccidtest"
	"atoom.id/key/yubikey/internal/piv"
)

// tap is a card of which a test sees every command APDU, and answers the ones it chooses in the card's place.
type tap struct {
	*pivtest.Card
	mu     sync.Mutex
	apdus  [][]byte
	answer func(apdu []byte) []byte // nil result: the card answers
}

func (p *tap) Exchange(apdu []byte) ([]byte, time.Duration) {
	p.mu.Lock()
	p.apdus = append(p.apdus, bytes.Clone(apdu))
	answer := p.answer
	p.mu.Unlock()
	if answer != nil {
		if r := answer(apdu); r != nil {
			return r, 0
		}
	}
	return p.Card.Exchange(apdu)
}

// addTapped is addCard with a tap between the reader and the card.
func (w *world) addTapped(o pivtest.Options) (*fakeCard, *tap) {
	fc := w.addCard(o, attestAs{})
	p := &tap{Card: fc.card}
	fc.dev = usbccidtest.NewDevice(w.clock, p, usbccidtest.Spec{VendorID: VendorYubico, ProductID: productYubiKey5})
	return fc, p
}

// breakOff has the card begin its answer to each command that match says true to, and break it off with the word sw.
func (p *tap) breakOff(sw uint16, match func(apdu []byte) bool) {
	begun := false
	p.answer = func(a []byte) []byte {
		switch {
		case match(a):
			begun = true
			return []byte{0x01, 0x61, 0x10}
		case a[1] == 0xC0 && begun:
			begun = false
			return []byte{byte(sw >> 8), byte(sw & 0xFF)}
		}
		return nil
	}
}

func strictDecls() []purpose.Declaration {
	return []purpose.Declaration{decl("sign", ES384, "9c", "once", "never")}
}

func metadataOf(slot byte) func([]byte) bool {
	return func(a []byte) bool { return a[1] == 0xF7 && a[3] == slot }
}

// commands is how many commands of an instruction the card got.
func commands(c *pivtest.Card, ins byte) (n int) {
	for _, e := range c.Log() {
		if e.INS == ins {
			n++
		}
	}
	return n
}

// direct sends to the card as another program would, past the driver.
type direct struct{ c *pivtest.Card }

func (d direct) Transmit(a []byte, _ time.Duration) ([]byte, error) {
	r, _ := d.c.Exchange(a)
	return r, nil
}

// makeBehindTheDriver puts a key into a slot that the driver found empty.
func makeBehindTheDriver(t *testing.T, c *pivtest.Card, slot byte) {
	t.Helper()
	card := piv.New(direct{c})
	if err := card.Authenticate(piv.AlgAES192, factoryManagementKey, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := card.Generate(slot, piv.AlgECCP384, piv.PINOnce, piv.TouchNever, time.Second); err != nil {
		t.Fatal(err)
	}
}

// Neither Ensure nor MakeKey makes a key over one that the card said "not found" of only after it had begun to describe it.
func TestNoKeyIsMadeOnABrokenOffAnswer(t *testing.T) {
	ctx := context.Background()
	for _, sw := range []uint16{piv.SWNotFound, piv.SWNoReference} {
		w := newWorld(t)
		c, p := w.addTapped(pivtest.Options{})
		s, err := w.start(Options{Purposes: strictDecls(), AllowFactoryDefaults: true, Card: &CardOptions{Allow: allowAll}})
		if err != nil {
			t.Fatal(err)
		}
		r := serve(t, s, true)
		makeBehindTheDriver(t, c.card, 0x9C)
		made := commands(c.card, 0x47)
		p.breakOff(sw, metadataOf(0x9C))

		if _, err := r.key.Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: "sign", Algorithm: ES384})); err == nil {
			t.Errorf("%04X: Ensure succeeded", sw)
		}
		cards, err := s.CardSetup()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cards.MakeKey(ctx, "sign", factoryManagementKey); err == nil {
			t.Errorf("%04X: MakeKey succeeded", sw)
		}
		if n := commands(c.card, 0x47) - made; n != 0 {
			t.Errorf("%04X: GENERATE was sent %d times over a key", sw, n)
		}
	}
}

// A certificate that is there is not written over, not removed as one that is not there, and not called absent.
func TestNoCertificateIsWrittenOverOnABrokenOffAnswer(t *testing.T) {
	ctx := context.Background()
	for _, sw := range []uint16{piv.SWNotFound, piv.SWNoReference} {
		w := newWorld(t)
		c, p := w.addTapped(pivtest.Options{})
		c.card.PutObject(pivtest.ObjectSlot9C, pivtest.CertificateObject([]byte("a certificate that is there")))
		s, err := w.start(Options{Purposes: strictDecls(), Card: &CardOptions{Allow: allowAll}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		cards, err := s.CardSetup()
		if err != nil {
			t.Fatal(err)
		}
		p.breakOff(sw, func(a []byte) bool { return a[1] == 0xCB && a[len(a)-2] == 0x0A })
		err = cards.WriteCertificate(ctx, CardCertificateWrite{Slot: "9c", Certificate: []byte("another one")}, factoryManagementKey)
		if err == nil || commands(c.card, 0xDB) != 0 {
			t.Errorf("%04X: WriteCertificate: %v, PUT DATA sent %d times", sw, err, commands(c.card, 0xDB))
		}
		err = cards.WriteCertificate(ctx, CardCertificateWrite{Slot: "9c", Remove: true}, factoryManagementKey)
		if err == nil || errors.Is(err, ErrCardAbsent) || commands(c.card, 0xDB) != 0 {
			t.Errorf("%04X: remove: %v, PUT DATA sent %d times", sw, err, commands(c.card, 0xDB))
		}
		if _, err := cards.ReadCertificate(ctx, "9c"); err == nil || errors.Is(err, ErrCardAbsent) {
			t.Errorf("%04X: ReadCertificate: %v", sw, err)
		}
	}
}

// Describe does not call such a slot empty, and DeleteKey does not answer that there is no key.
func TestNoSlotIsCalledEmptyOnABrokenOffAnswer(t *testing.T) {
	ctx := context.Background()
	for _, sw := range []uint16{piv.SWNotFound, piv.SWNoReference} {
		w := newWorld(t)
		c, p := w.addTapped(pivtest.Options{})
		s, err := w.start(Options{Purposes: strictDecls(), Card: &CardOptions{Allow: allowAll}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		cards, err := s.CardSetup()
		if err != nil {
			t.Fatal(err)
		}
		makeBehindTheDriver(t, c.card, 0x9C)
		p.breakOff(sw, metadataOf(0x9C))
		d, err := cards.Describe(ctx)
		if err != nil {
			t.Fatalf("%04X: Describe: %v", sw, err)
		}
		for _, slot := range d.Slots {
			if slot.Slot == "9c" && slot.Key != CardNotReported {
				t.Errorf("%04X: Describe says of the slot: %v", sw, slot.Key)
			}
		}
		err = cards.DeleteKey(ctx, "9c", []byte("the key that the caller expects"), factoryManagementKey)
		if err == nil || errors.Is(err, ErrCardAbsent) || commands(c.card, 0xF6) != 0 {
			t.Errorf("%04X: DeleteKey: %v, sent %d times", sw, err, commands(c.card, 0xF6))
		}
	}
}

// A broken-off word of the security status is not "nobody touched" or "the PIN is needed": the held PIN stays.
func TestABrokenOffSecurityStatusIsAFailure(t *testing.T) {
	for _, touch := range []string{"never", "always"} {
		w := newWorld(t)
		_, p := w.addTapped(pivtest.Options{})
		r := w.run(Options{Purposes: []purpose.Declaration{decl("sign", ES384, "9c", "once", touch)}, AllowFactoryDefaults: true})
		r.ensure(t, "sign", ES384)
		if err := r.doUnlock(pivtest.DefaultPIN, keyv1alpha1.PinHold_PIN_HOLD_SESSION); err != nil {
			t.Fatal(err)
		}
		p.breakOff(piv.SWSecurity, func(a []byte) bool { return a[1] == 0x87 && a[3] == 0x9C })
		wantRefusal(t, "Sign, touch "+touch, r.sign("sign", ES384), connect.CodeInternal, reasonStore)
		if got := r.status(t); got.GetLocked() {
			t.Errorf("touch %s: the driver locked itself", touch)
		}
	}
}

// Nor is it "the management key is wrong".
func TestABrokenOffAnswerToTheManagementKeyIsAFailure(t *testing.T) {
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{})
	s, err := w.start(Options{Purposes: strictDecls(), Card: &CardOptions{Allow: allowAll}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	cards, err := s.CardSetup()
	if err != nil {
		t.Fatal(err)
	}
	steps := 0
	p.breakOff(piv.SWSecurity, func(a []byte) bool {
		if a[1] == 0x87 && a[3] == 0x9B {
			steps++
			return steps == 2
		}
		return false
	})
	if got, err := cards.CheckManagementKey(context.Background(), factoryManagementKey); err == nil {
		t.Errorf("CheckManagementKey answered %+v", got)
	}
}

// A broken-off word is not the card's verdict on a key: the proof of the key counts as not read, and is read again.
func TestABrokenOffAnswerIsNoVerdict(t *testing.T) {
	for _, sw := range []uint16{piv.SWNotFound, piv.SWNoReference, piv.SWWrongData, piv.SWUnknownINS} {
		word := []byte{byte(sw >> 8), byte(sw & 0xFF)}
		_, err := piv.New(&answers{word}).Attest(0x9A, time.Second)
		if !verdict(err) {
			t.Errorf("%04X is a verdict: %v", sw, err)
		}
		_, err = piv.New(&answers{{0x01, 0x61, 0x10}, word}).Attest(0x9A, time.Second)
		if verdict(err) {
			t.Errorf("%04X after a begun answer is no verdict: %v", sw, err)
		}
	}
}

// answers answers each command with the next of its answers.
type answers [][]byte

func (a *answers) Transmit([]byte, time.Duration) ([]byte, error) {
	r := (*a)[0]
	*a = (*a)[1:]
	return r, nil
}
