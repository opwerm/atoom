package socket

import (
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"
)

// goAwayGrace is how long a connection that is told to leave has to do it before it is closed.
const goAwayGrace = time.Second

// goAway is the HTTP/2 frame that asks a client to open no more streams: GOAWAY, no error, any stream still taken.
var goAway = []byte{0, 0, 8, 7, 0, 0, 0, 0, 0, 0x7f, 0xff, 0xff, 0xff, 0, 0, 0, 0}

// idleCloser closes the connections of one server that have had no request for a time.
//
// It stands in for http.Server.IdleTimeout, so that a closed connection is free at once.
type idleCloser struct {
	after time.Duration

	mu     sync.Mutex
	timers map[net.Conn]*time.Timer
}

// limitIdle gives srv the idle limit d for HTTP/1.1 and HTTP/2 alike, in place of srv.IdleTimeout. A ConnState that srv has is
// still called.
func limitIdle(srv *http.Server, d time.Duration) {
	i := &idleCloser{after: d, timers: map[net.Conn]*time.Timer{}}
	next := srv.ConnState
	srv.IdleTimeout = -1 // none of net/http's own
	srv.ConnState = func(c net.Conn, s http.ConnState) {
		i.state(c, s)
		if next != nil {
			next(c, s)
		}
	}
}

func (i *idleCloser) state(c net.Conn, s http.ConnState) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if t := i.timers[c]; t != nil {
		t.Stop()
		delete(i.timers, c)
	}
	if s == http.StateIdle {
		i.arm(c, i.after, i.expire)
	}
}

// arm calls f after d, unless the state of c changed by then. i.mu is held, here and when f is called, so that f decides about an
// idle connection: a request that arrives is counted before that or after it, never in between. What f returns is done without
// i.mu, which a Write or a Close that waits must not hold.
func (i *idleCloser) arm(c net.Conn, d time.Duration, f func(net.Conn) (then func())) *time.Timer {
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		i.mu.Lock()
		var then func()
		if i.timers[c] == t {
			delete(i.timers, c)
			then = f(c)
		}
		i.mu.Unlock()
		if then != nil {
			then()
		}
	})
	i.timers[c] = t
	return t
}

// expire ends an idle connection. An HTTP/2 client is told first and has a moment to leave; a call it sends in that moment is taken.
// i.mu is held.
func (i *idleCloser) expire(c net.Conn) func() {
	tc, ok := c.(*tls.Conn)
	// The handshake of an idle connection is over, so its state is there at once.
	if !ok || tc.ConnectionState().NegotiatedProtocol != "h2" {
		return i.close(c)
	}
	closing := i.arm(c, goAwayGrace, i.close)
	return func() {
		i.mu.Lock()
		idle := i.timers[c] == closing // no request since
		i.mu.Unlock()
		if !idle {
			return
		}
		// The frame is written beside the HTTP/2 server, with one Write, which TLS keeps together. It can land inside a frame of
		// the server only between the two writes in which the server sends a frame that does not fit its buffer.
		//
		// The one known case: a client that took almost nothing for the whole idle time and reset its streams while such a frame
		// was blocked. The connection then counts as idle with half a frame still to send, so these bytes can end up inside it,
		// and the client reads a broken frame. It is kept: it touches only that connection, which has no call and is closed a
		// moment later. If the client takes nothing now, the close ends the wait.
		_, _ = tc.Write(goAway)
	}
}

// close forgets c and returns what closes it. i.mu is held.
func (i *idleCloser) close(c net.Conn) func() {
	delete(i.timers, c)
	return func() { _ = c.Close() }
}
