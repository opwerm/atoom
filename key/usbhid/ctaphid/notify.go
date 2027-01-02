package ctaphid

import (
	"context"
	"sync"
)

// notifier calls onWait on a goroutine of its own, so that a function that blocks or panics cannot keep the request from being
// cancelled. A nil notifier does nothing.
type notifier struct {
	fn   func(Status)
	wake func()

	mu      sync.Mutex
	queue   []Status
	closed  bool // no more is queued
	dropped bool // nothing more is delivered
	failure any  // what fn panicked with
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
		if n.dropped || (n.closed && len(n.queue) == 0) {
			n.mu.Unlock()
			return
		}
		if len(n.queue) == 0 {
			n.mu.Unlock()
			<-n.kick
			continue
		}
		s := n.queue[0]
		n.queue = n.queue[1:]
		n.mu.Unlock()
		n.fn(s)
	}
}

func (n *notifier) signal() {
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

func (n *notifier) push(s Status) {
	if n == nil {
		return
	}
	n.mu.Lock()
	if !n.closed {
		n.queue = append(n.queue, s)
	}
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

// finish waits until every status was delivered, but not past the end of ctx: after it returns no further call of fn starts. A
// panic of fn that happened by then goes on in the goroutine of the caller.
func (n *notifier) finish(ctx context.Context) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	n.signal()
	select {
	case <-n.done:
	case <-ctx.Done():
	}
	n.mu.Lock()
	n.dropped = true
	p := n.failure
	n.mu.Unlock()
	n.signal()
	if p != nil {
		panic(p)
	}
}
