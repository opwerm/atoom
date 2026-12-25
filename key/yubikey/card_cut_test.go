package yubikey

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid"
)

// A call cut at every USB transfer, out and in, and what its Go error then says. card_pull_test.go pulls the card at every command; this
// one goes below it: also between a command and its status word, and in a status word that arrives in part.

// step is one bulk transfer: its direction and, for a command APDU going out, its instruction.
type step struct {
	out bool
	ins byte
}

// stepper counts the bulk transfers from the moment it is armed, and does something at one of them.
type stepper struct {
	armed bool
	at    int
	do    func(p *stepPort, out bool, data []byte, timeout time.Duration) (int, error) // nil: only record
	trace []step
	// seen is given every transfer out, with the driver's own buffer; an error fails the transfer.
	seen func(data []byte) error
}

type stepBus struct {
	bus
	s *stepper
}

func (b stepBus) open(c usbccid.Candidate) (usbccid.Port, error) {
	p, err := b.bus.open(c)
	if err != nil {
		return nil, err
	}
	return &stepPort{Port: p, s: b.s}, nil
}

type stepPort struct {
	usbccid.Port
	s    *stepper
	gone bool
}

func (p *stepPort) transfer(out bool, ep uint8, data []byte, timeout time.Duration) (int, error) {
	if p.gone {
		return 0, usbccid.ErrGone
	}
	if out && p.s.seen != nil {
		if err := p.s.seen(data); err != nil {
			return 0, err
		}
	}
	if p.s.armed {
		const xfrBlock, header = 0x6F, 10
		st := step{out: out}
		if out && len(data) >= header+2 && data[0] == xfrBlock {
			st.ins = data[header+1]
		}
		hit := len(p.s.trace) == p.s.at
		p.s.trace = append(p.s.trace, st)
		if hit && p.s.do != nil {
			return p.s.do(p, out, data, timeout)
		}
	}
	return p.pass(out, ep, data, timeout)
}

func (p *stepPort) pass(out bool, ep uint8, data []byte, timeout time.Duration) (int, error) {
	if out {
		return p.Port.BulkOut(ep, data, timeout)
	}
	return p.Port.BulkIn(ep, data, timeout)
}

func (p *stepPort) BulkOut(ep uint8, data []byte, timeout time.Duration) (int, error) {
	return p.transfer(true, ep, data, timeout)
}

func (p *stepPort) BulkIn(ep uint8, data []byte, timeout time.Duration) (int, error) {
	return p.transfer(false, ep, data, timeout)
}

// The ways a transfer fails: the card is gone, the transfer runs out of time (as a deadline does), or it moves half of what it should.
func failures() map[string]func(cancel context.CancelFunc) func(*stepPort, bool, []byte, time.Duration) (int, error) {
	type do = func(*stepPort, bool, []byte, time.Duration) (int, error)
	return map[string]func(context.CancelFunc) do{
		"gone": func(context.CancelFunc) do {
			return func(p *stepPort, _ bool, _ []byte, _ time.Duration) (int, error) {
				p.gone = true
				return 0, usbccid.ErrGone
			}
		},
		"timeout": func(context.CancelFunc) do {
			return func(*stepPort, bool, []byte, time.Duration) (int, error) { return 0, usbccid.ErrTimeout }
		},
		"half": func(context.CancelFunc) do {
			return func(p *stepPort, out bool, data []byte, timeout time.Duration) (int, error) {
				if out {
					return len(data) / 2, nil
				}
				n, err := p.Port.BulkIn(0x82, data, timeout)
				return n / 2, err
			}
		},
		// Not a failure of the transfer: the caller's context ends here, and the transfer goes through.
		"canceled": func(cancel context.CancelFunc) do {
			return func(p *stepPort, out bool, data []byte, timeout time.Duration) (int, error) {
				cancel()
				ep := uint8(0x82)
				if out {
					ep = 0x02
				}
				return p.pass(out, ep, data, timeout)
			}
		},
	}
}

func (w *world) runSteps(o Options, s *stepper) running {
	w.t.Helper()
	o.Serial = pivtest.DefaultSerial
	svc, err := newService(o, deps{bus: stepBus{w.bus, s}, verifier: w.ver, clock: w.clock, transfer: 20 * time.Second, now: w.clock.Now})
	if err != nil {
		w.t.Fatal(err)
	}
	return serve(w.t, svc, true)
}

// For every changing call, cut at every transfer: before the command that changes the card is given out, "not sent", and the card is as
// before; from there until its status word is in, "unknown", and the card is as before or as after; after it, the call's own answer and
// the card as after. A canceled context stops a call only before the command (before its first part), and never after.
func TestTheGoErrorOfACutAtEveryTransfer(t *testing.T) {
	for _, call := range changingCalls() {
		t.Run(call.name, func(t *testing.T) {
			setup := func(t *testing.T) (*fakeCard, running, *stepper) {
				t.Helper()
				w := newWorld(t)
				s := &stepper{}
				c := w.addCard(call.options, attestAs{})
				r := w.runSteps(cardOptions(), s)
				if call.ready != nil {
					call.ready(t, w, c, r)
				}
				for range call.touches {
					c.card.Touch(time.Second)
				}
				return c, r, s
			}
			_, r, s := setup(t)
			// snapshot reads the card, which takes no touch: the touches of the call stay.
			before := snapshot(t, r)
			s.armed, s.at = true, -1
			if err := call.inGo(context.Background(), goSetup(t, r.s)); err != nil {
				t.Fatalf("with no cut: %v", err)
			}
			s.armed = false
			trace := s.trace
			after := snapshot(t, r)
			if before == after {
				t.Fatal("the call changed nothing that can be read back")
			}
			// The command goes out at send, the last part of a command in parts, and its answer is in at end.
			// first is where a command in parts begins: from there the driver no longer asks whether the caller is there.
			send, first := -1, -1
			for i, st := range trace {
				if st.out && st.ins == call.sends {
					if first < 0 {
						first = i
					}
					send = i
				}
			}
			if send < 0 {
				t.Fatalf("INS %02X was not sent", call.sends)
			}
			end := send
			for end+1 < len(trace) && !trace[end+1].out {
				end++
			}
			if end == send {
				t.Fatal("no answer was read")
			}
			for name, failure := range failures() {
				for at := range trace {
					c, r, s := setup(t)
					ctx, cancel := context.WithCancel(context.Background())
					s.armed, s.at, s.do, s.trace = true, at, failure(cancel), nil
					sent := countINS(c.card, call.sends)
					err := call.inGo(ctx, goSetup(t, r.s))
					s.armed = false
					cancel()
					if len(s.trace) <= at {
						t.Fatalf("%s at %d: the call did not come so far", name, at)
					}
					now := snapshot(t, r)
					var ce *CardError
					if err != nil && !errors.As(err, &ce) {
						t.Fatalf("%s at %d: not a *CardError: %v", name, at, err)
					}
					bad := func(want string) {
						t.Helper()
						t.Errorf("%s at transfer %d of %d (the command goes out at %d, its answer is in at %d): %v; changed %t; want %s",
							name, at, len(trace), send, end, err, now != before, want)
					}
					switch {
					case name == "canceled" && at < first:
						if !errors.Is(err, context.Canceled) || ce.Sent() || ce.MayHaveSpentTry() || ce.MayHaveChanged() || now != before {
							bad("canceled, not sent")
						}
					case name == "canceled":
						if err != nil || now != after {
							bad("success")
						}
					case at < send:
						if ce == nil || ce.Sent() || ce.MayHaveSpentTry() || ce.MayHaveChanged() || errors.Is(err, ErrCardOutcomeUnknown) ||
							!errors.Is(err, ErrCardGone) || now != before {
							bad("not sent")
						}
					case at <= end:
						if !errors.Is(err, ErrCardOutcomeUnknown) || !errors.Is(err, ErrCardGone) || !ce.Sent() ||
							!slices.Equal(ce.Parts(), goParts(call.parts)) || (now != before && now != after) {
							bad("unknown")
						}
					default:
						// The command was answered. Only MakeKey reads the card afterwards: it says that the key is there.
						if err != nil && (call.name != "MakeKey" || ce.Change() != CardAnswered || !ce.MayHaveChanged() || !errors.Is(err, ErrCardGone)) {
							bad("the answer of the call")
						}
						if now != after {
							bad("the card as after the call")
						}
					}
					if n := countINS(c.card, call.sends) - sent; n > countSteps(trace, call.sends) {
						t.Errorf("%s at %d: INS %02X was sent %d times", name, at, call.sends, n)
					}
					pivtest.RequireNoForbidden(t, c.card)
				}
			}
			t.Logf("%d transfers, the command at %d to %d", len(trace), send, end)
		})
	}
}

func goParts[P ~int32](parts []P) []CardPart {
	out := make([]CardPart, len(parts))
	for i, p := range parts {
		out[i] = CardPart(p)
	}
	return out
}

func countSteps(trace []step, ins byte) int {
	n := 0
	for _, s := range trace {
		if s.out && s.ins == ins {
			n++
		}
	}
	return n
}
