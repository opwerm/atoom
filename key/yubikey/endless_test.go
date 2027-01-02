package yubikey

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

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

// A caller that goes stops the look before the next APDU, also in an answer that drips, and the session is ended.
func TestACallerThatGoesStopsBeforeTheNextCommand(t *testing.T) {
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	for _, body := range []int{0, 1} {
		ctx, cancel := context.WithCancel(context.Background())
		n := p.endlessly(0xF7, body)
		inner := p.answer
		p.answer = func(a []byte) []byte { cancel(); return inner(a) }
		p.apdus = nil
		_, err := h.Look(ctx)
		after := 0
		for _, a := range p.apdus {
			if a[1] == 0xF7 || a[1] == 0xC0 {
				after++
			}
		}
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCardGone) || *n > 1 || after > 1 {
			t.Errorf("%d: %v, %d exchanges", body, err, after)
		}
		if h.sess != nil {
			t.Errorf("%d: the session is kept", body)
		}
		p.answer = nil
		look(t, h)
	}
	// The same in the search: the caller goes at SELECT, and GET SERIAL is not sent.
	_ = h.Close()
	ctx, cancel := context.WithCancel(context.Background())
	p.answer = func([]byte) []byte { cancel(); return nil }
	p.apdus = nil
	if _, err := openCard(ctx, CardHandleOptions{Serial: pivtest.DefaultSerial}, w.deps()); !errors.Is(err, context.Canceled) || len(p.apdus) != 1 {
		t.Errorf("the search: %v, %d commands", err, len(p.apdus))
	}
}

// A caller that waits for the search of another goes when its context ends.
func TestTheWaitForAnotherSearchEndsWithTheContext(t *testing.T) {
	w := newWorld(t)
	_, p := w.addTapped(pivtest.Options{Serial: 1111})
	held, free := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.answer = func([]byte) []byte {
		once.Do(func() { close(held); <-free })
		return nil
	}
	first := make(chan error, 1)
	go func() {
		h, err := openCard(context.Background(), CardHandleOptions{Serial: 1111}, w.deps())
		if err == nil {
			err = h.Close()
		}
		first <- err
	}()
	<-held
	second := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := openCard(ctx, CardHandleOptions{Serial: 2222}, w.deps())
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the second search waits for the first")
	}
	close(free)
	if err := <-first; err != nil {
		t.Error(err)
	}
}

// An attestation that did not come is not always "the card made none".
func TestWhatAFailedAttestationIsCalled(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c, p := w.addTapped(pivtest.Options{})
	c.card.PutShownKey(0x9A, pivtest.Shown{Algorithm: piv.AlgECCP256, Origin: 1, Attestation: bytes.Repeat([]byte{7}, 300)})
	h := w.openCard(t, CardHandleOptions{Serial: pivtest.DefaultSerial})
	for _, sw := range []uint16{0x6A80, 0x6F00} {
		p.breakOff(sw, func(a []byte) bool { return a[1] == 0xF9 })
		if _, err := h.ReadAttestation(ctx, 0x9A); !errors.Is(err, ErrUnreadableAnswer) || errors.Is(err, ErrNoAttestation) {
			t.Errorf("broken off with %04X: %v", sw, err)
		}
	}
	for sw, none := range map[uint16]bool{0x6A80: true, 0x6A82: true, 0x6F00: false, 0x6581: false} {
		p.answer = func(a []byte) []byte {
			if a[1] == 0xF9 {
				return []byte{byte(sw >> 8), byte(sw & 0xFF)}
			}
			return nil
		}
		if _, err := h.ReadAttestation(ctx, 0x9A); err == nil || errors.Is(err, ErrNoAttestation) != none {
			t.Errorf("%04X: %v", sw, err)
		}
	}
}
