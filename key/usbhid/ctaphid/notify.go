package ctaphid

import (
	"context"
	"sync"
)

// notifier calls onWait on a goroutine of its own, so that a function that blocks or panics cannot keep the request from being
// cancelled. It keeps only the newest status: a function that is slow never hears of one that is out of date. A nil notifier
// does nothing.
type notifier struct {
	fn   func(Status)
	wake func()

	mu      sync.Mutex
	next    Status // the status to tell, zero for none
	closed  bool   // no more is taken
	failure any    // what fn panicked with
	kick    chan struct{}
	done    chan struct{}
}

func newNotifier(fn func(Status), wake func()) *notifier {
	if fn == nil {
		return nil
	}
	n := &notifier{fn: fn, wake: wake, kick: make(chan struct{}, 1), done: make(chan struct{})}
	go n.run()
	return n
}

func (n *notifier) run() {
	defer close(n.done)
	defer func() {
		if p := recover(); p != nil {
			n.mu.Lock()
			n.failure = p
			n.mu.Unlock()
			n.wake()
		}
	}()
	for {
		n.mu.Lock()
		s, closed := n.next, n.closed
		n.next = 0
		n.mu.Unlock()
		switch {
		case s != 0:
			n.fn(s)
		case closed:
			return
		default:
			<-n.kick
		}
	}
}

func (n *notifier) signal() {
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

// push replaces the status that waits to be told.
func (n *notifier) push(s Status) {
	if n == nil {
		return
	}
	n.mu.Lock()
	if !n.closed {
		n.next = s
	}
	n.mu.Unlock()
	n.signal()
}

// drop ends the telling: the answer is there, or the call gives up. A status that waits is forgotten.
func (n *notifier) drop() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.closed, n.next = true, 0
	n.mu.Unlock()
	n.signal()
}

// failed reports whether fn has panicked.
func (n *notifier) failed() bool {
	if n == nil {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.failure != nil
}

// finish waits for a call of fn that runs, but not past the end of ctx: after it returns no further call of fn starts. A panic
// of fn that happened by then goes on in the goroutine of the caller.
func (n *notifier) finish(ctx context.Context) {
	if n == nil {
		return
	}
	n.drop()
	select {
	case <-n.done:
	case <-ctx.Done():
	}
	n.mu.Lock()
	p := n.failure
	n.mu.Unlock()
	if p != nil {
		panic(p)
	}
}
