package yubikey

import (
	"context"
	"errors"
	"testing"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/yubikey/internal/piv"
)

// endlessly has the card answer each command of the instruction ins, and every GET RESPONSE after it, with "more waits" and body octets.
// The count of the exchanges is in the int.
func (p *tap) endlessly(ins byte, body int) *int {
	n, begun := 0, false
	p.answer = func(a []byte) []byte {
		begun = a[1] == ins || (begun && a[1] == 0xC0)
		if !begun {
			return nil
		}
		n++
		return append(make([]byte, body), 0x61, 0x00)
	}
	return &n
}

// A card whose answer does not end fails the search and the call, after a bounded number of exchanges.
func TestAnAnswerThatDoesNotEndFailsTheCall(t *testing.T) {
	ctx := context.Background()
	for _, body := range []int{0, 1} {
		// At SELECT, in the search.
		w := newWorld(t)
		_, p := w.addTapped(pivtest.Options{})
		n := p.endlessly(0xA4, body)
		if _, err := w.start(Options{Purposes: strictDecls()}); !errors.Is(err, piv.ErrMalformed) || *n > 101 {
			t.Errorf("%d: the search: %v after %d exchanges", body, err, *n)
		}
		// In a call of the driver.
		p.answer = nil
		s, err := w.start(Options{Purposes: strictDecls(), Card: &CardOptions{Allow: allowAll}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		cards, err := s.CardSetup()
		if err != nil {
			t.Fatal(err)
		}
		n = p.endlessly(0xF7, body)
		if _, err := cards.Describe(ctx); err == nil || *n > 101 {
			t.Errorf("%d: Describe: %v after %d exchanges", body, err, *n)
		}
	}
}
