package yubikey

import (
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid/usbccidtest"
)

// brokenAnswer begins the answer to one instruction with 61xx, after the card carried the command out, and ends it with a word.
type brokenAnswer struct {
	*pivtest.Card
	ins   byte
	sw    []byte
	on    bool
	begun bool
}

func (c *brokenAnswer) Exchange(apdu []byte) ([]byte, time.Duration) {
	switch {
	case c.begun && len(apdu) > 1 && apdu[1] == 0xC0:
		c.begun = false
		return c.sw, 0
	case c.on && len(apdu) > 1 && apdu[1] == c.ins:
		_, wait := c.Card.Exchange(apdu)
		c.begun = true
		return []byte{0x61, 0x10}, wait
	}
	return c.Card.Exchange(apdu)
}

// A card that began its answer to a command and broke it off says nothing of the command: the outcome is "unknown", whatever the word.
func TestAnAnswerThatBreaksOffIsUnknown(t *testing.T) {
	w := newWorld(t)
	fc := w.addCard(pivtest.Options{}, attestAs{})
	bc := &brokenAnswer{Card: fc.card, ins: 0xF6, sw: []byte{0x6D, 0x00}}
	fc.dev = usbccidtest.NewDevice(w.clock, bc, usbccidtest.Spec{VendorID: VendorYubico, ProductID: productYubiKey5})
	r := w.run(cardOptions())
	k, err := r.makeKey("root", factoryManagementKey)
	if err != nil {
		t.Fatal(err)
	}
	bc.on = true
	wantOutcome(t, "DeleteKey", r.deleteKey("9c", k.GetSpkiDer(), factoryManagementKey), connect.CodeUnavailable, reasonCard, isUnknown, partKey)
	bc.on = false
	if s := slotState(t, r.describe(t), "9c"); s.GetKey() != no {
		t.Errorf("slot 9c: %v", s)
	}
}
