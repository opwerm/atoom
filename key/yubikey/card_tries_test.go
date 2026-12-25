package yubikey

import (
	"testing"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
)

// 63CF means "15 or more": the number is then read from the metadata, and left out when the card does not give it there.
func TestMoreThanFifteenTries(t *testing.T) {
	w := newWorld(t)
	_, wc := w.addWordCard(pivtest.Options{MaxPINTries: 20, MaxPUKTries: 30}, 0xF7, 0x6D00, false)
	r := w.run(cardOptions())
	for _, v := range []struct {
		name   string
		reason string
		change func(current, next string, last bool) error
		tries  cardv1alpha1.CardPart
		left   int32
	}{
		{"PIN", reasonPIN, r.changePin, partPINTries, 19},
		{"PUK", reasonPUK, r.changePuk, partPUKTries, 29},
	} {
		wc.on = false
		out := wantOutcome(t, v.name, v.change("wrong-0", "new-val", false), connect.CodePermissionDenied, v.reason, wasAnswered, v.tries)
		if out.TriesLeft == nil || out.GetTriesLeft() != v.left {
			t.Errorf("%s: %v, want %d tries left", v.name, out, v.left)
		}
		wc.on = true
		out = wantOutcome(t, v.name, v.change("wrong-0", "new-val", true), connect.CodePermissionDenied, v.reason, wasAnswered, v.tries)
		if out.TriesLeft != nil {
			t.Errorf("%s without metadata: %v, want no number", v.name, out)
		}
	}
}
