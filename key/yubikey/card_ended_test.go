package yubikey

import (
	"context"
	"errors"
	"sync"
	"testing"

	"atoom.id/key/pivattest/pivtest"
)

// endable is a context that a test ends with the error it chooses, so that a deadline runs out at the moment the test says.
type endable struct {
	context.Context
	once sync.Once
	done chan struct{}
	err  error
}

func newEndable() *endable {
	return &endable{Context: context.Background(), done: make(chan struct{})}
}

func (c *endable) end(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
	})
}

func (c *endable) Done() <-chan struct{} { return c.done }

func (c *endable) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// A call that stopped because the caller's context ended says which way it ended, in the queue and right before the command.
func TestACancelAndADeadlineAreToldApart(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		other := context.DeadlineExceeded
		if errors.Is(cause, context.DeadlineExceeded) {
			other = context.Canceled
		}
		for _, where := range []string{"in the queue", "before the command"} {
			t.Run(cause.Error()+" "+where, func(t *testing.T) {
				w := newWorld(t)
				s := &stepper{}
				card := w.addCard(pivtest.Options{}, attestAs{})
				r := w.runSteps(cardOptions(), s)
				c, ctx := goSetup(t, r.s), newEndable()
				if where == "in the queue" {
					r.s.card <- struct{}{} // another call has the card
					ctx.end(cause)
				} else {
					s.seen = func([]byte) error { ctx.end(cause); return nil }
				}
				err := c.ChangePuk(ctx, []byte(factoryPUK), []byte(testPUK), false)
				s.seen = nil
				if where == "in the queue" {
					<-r.s.card
				}
				var cerr *CardError
				if !errors.As(err, &cerr) || cerr.Reason() != reasonCanceled || cerr.Sent() {
					t.Fatalf("got %v", err)
				}
				if !errors.Is(err, cause) || errors.Is(err, other) {
					t.Errorf("matches %v: %t; matches %v: %t", cause, errors.Is(err, cause), other, errors.Is(err, other))
				}
				if n := countINS(card.card, 0x24); n != 0 {
					t.Errorf("the change was sent %d times", n)
				}
			})
		}
	}
}

// A card that answers "blocked" to a value compared nothing: the value is not said to be wrong. A card that counts its last try down
// did compare it.
func TestABlockedAnswerDoesNotSayTheValueIsWrong(t *testing.T) {
	for _, v := range []struct {
		name  string
		sw    uint16
		wrong bool
	}{{"6983", 0x6983, false}, {"63C0", 0x63C0, true}} {
		t.Run(v.name, func(t *testing.T) {
			w := newWorld(t)
			_, wc := w.addWordCard(pivtest.Options{}, 0x24, v.sw, false)
			r := w.run(cardOptions())
			c := goSetup(t, r.s)
			wc.on = true
			err := c.CheckPuk(context.Background(), []byte(factoryPUK), true)
			if !errors.Is(err, ErrCardBlocked) || errors.Is(err, ErrCardWrongSecret) != v.wrong {
				t.Fatalf("got %v; wrong secret: %t", err, errors.Is(err, ErrCardWrongSecret))
			}
		})
	}
}
