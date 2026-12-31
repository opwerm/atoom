package socket

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// The limits of a server's connections. The Rust listeners have the same.
const (
	// DefaultAnswerTimeout is how long an answer may make no progress before its stream is ended, unless Config.AnswerTimeout
	// (TLSConfig.AnswerTimeout) says otherwise.
	DefaultAnswerTimeout = 2 * time.Minute
	// DefaultTLSMaxConcurrentStreams is how many streams one HTTP/2 connection of the network listener has open at once, unless
	// TLSConfig.MaxConcurrentStreams says otherwise.
	DefaultTLSMaxConcurrentStreams = 100
	// DefaultMaxConcurrentStreams is the same on a UNIX socket, where one connection often carries the calls of many people.
	DefaultMaxConcurrentStreams = 250
	// DefaultMaxReadFrameSize is the largest HTTP/2 frame a server reads, unless MaxReadFrameSize says otherwise.
	DefaultMaxReadFrameSize = 16 << 10

	maxStreamsSetting = 10000
	maxFrameSetting   = 1<<24 - 1
	// DefaultReceiveWindow is what the network listener holds of request bodies before the handler reads them, for one connection and
	// for one stream (the flow control window of HTTP/2), unless TLSConfig.ReceiveWindow says otherwise.
	DefaultReceiveWindow = 1 << 20
	minReceiveWindow     = 64<<10 - 1
	maxReceiveWindow     = 16 << 20
	// answerPiece is the most that is written under one deadline: a write that is larger is made in pieces, so that progress counts.
	// Smaller pieces make downloads on a fast line slower; with these a stream has to take about 2.2 KB a second at the default.
	answerPiece = 256 << 10
	// answerPiece1 is the same for HTTP/1.x, whose writes go to the connection itself: smaller, so that a peer that takes a few
	// KB a second ends each piece in time.
	answerPiece1 = 128 << 10
	// trimmed is the longest header value or path that is kept of a call that was refused.
	trimmed = 1 << 10
)

// refusalTimeout is the whole time an answer to a refused call has, from the refusal to its last byte. A variable for the tests.
var refusalTimeout = 10 * time.Second

// limits are the settings of one server's connections.
type limits struct {
	streams, frame int
	answer         time.Duration
	refusal        time.Duration // refusalTimeout as the server was made
}

// newLimits checks the settings of a configuration; 0 is the default, and a value out of range is refused.
func newLimits(streams, frame int, answer time.Duration, defStreams int) (limits, error) {
	switch {
	case streams < 0 || streams > maxStreamsSetting:
		return limits{}, fmt.Errorf("socket: MaxConcurrentStreams %d is not within 1 and %d", streams, maxStreamsSetting)
	case frame != 0 && (frame < DefaultMaxReadFrameSize || frame > maxFrameSetting):
		return limits{}, fmt.Errorf("socket: MaxReadFrameSize %d is not within %d and %d", frame, DefaultMaxReadFrameSize, maxFrameSetting)
	case answer < 0:
		return limits{}, fmt.Errorf("socket: an AnswerTimeout of %s", answer)
	}
	l := limits{streams: streams, frame: frame, answer: answer, refusal: refusalTimeout}
	if l.streams == 0 {
		l.streams = defStreams
	}
	if l.frame == 0 {
		l.frame = DefaultMaxReadFrameSize
	}
	if l.answer == 0 {
		l.answer = DefaultAnswerTimeout
	}
	return l, nil
}

// apply sets the limits on srv, whose Handler is set.
func (l limits) apply(srv *http.Server) {
	if srv.HTTP2 == nil {
		srv.HTTP2 = &http.HTTP2Config{}
	}
	srv.HTTP2.MaxConcurrentStreams = l.streams
	srv.HTTP2.MaxReadFrameSize = l.frame
	// The deadline of a stream ends that stream; this one ends a connection that takes no byte at all.
	srv.HTTP2.WriteByteTimeout = l.answer
	// What net/http answers by itself never reaches the handler below: it has the time of a refusal. Every request that it can
	// hand to a handler does reach it.
	srv.DisableGeneralOptionsHandler = true
	// A WriteTimeout that the host set is kept, for what net/http answers itself and for every answer of the handler.
	hosts := max(srv.WriteTimeout, 0)
	if hosts == 0 {
		srv.WriteTimeout = l.refusal
	}
	next := srv.Handler
	reads := max(srv.ReadTimeout, 0)
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := &answer{ResponseWriter: w, rc: http.NewResponseController(w), timeout: l.answer, refusal: l.refusal, piece: answerPiece}
		if r.ProtoMajor < 2 {
			a.piece, a.http1 = answerPiece1, true
			if reads > 0 {
				a.hostRead = time.Now().Add(reads)
			}
		}
		if hosts > 0 {
			a.host = time.Now().Add(hosts)
		}
		var out http.ResponseWriter = a
		if _, ok := w.(http.Hijacker); ok {
			out = hijackable{a}
		}
		a.begin()
		defer a.over() // no timer of the answer acts on a request that is over, also after a panic
		next.ServeHTTP(out, r)
		a.end()
	})
}

// LimitServer gives srv, a server that a host makes itself on a UNIX socket, the limits of [Serve] with their defaults: the largest
// frame read, the end of an answer that makes no progress, and 10 seconds for what net/http answers by itself. It keeps
// srv.IdleTimeout (or ReadTimeout), but closes an idle connection itself. Set srv.Handler first. [LimitRefusal] is for the handler
// that refuses. A host that sets srv.Handler or srv.ConnState afterwards takes these limits, or the closing of idle connections,
// away again.
func LimitServer(srv *http.Server) {
	l, _ := newLimits(0, 0, 0, DefaultMaxConcurrentStreams) // the defaults are within range
	l.apply(srv)
	// An idle limit that the host set is kept, but not by net/http, whose HTTP/2 server would hold a closed connection for it.
	d := srv.IdleTimeout
	if d == 0 {
		d = srv.ReadTimeout
	}
	if d > 0 {
		limitIdle(srv, d)
	}
}

// LimitRefusal is called before a refusal is written by a handler behind [LimitServer] (or behind [Serve] and [ServeTLS]): the whole
// answer, and what is left of the request's body, then have 10 seconds in all. It drops what the refused request still holds: its body
// and its long header values. w is the writer the handler was given.
func LimitRefusal(w http.ResponseWriter, r *http.Request) {
	fixAnswer(w)
	if r.ProtoMajor >= 2 && r.Body != nil {
		_ = r.Body.Close() // what arrived is freed, and what still arrives is discarded
	}
	for k, v := range r.Header {
		if !keptOfRefused[k] || len(v) != 1 || len(v[0]) > trimmed {
			delete(r.Header, k)
		}
	}
	if len(r.URL.Path) > trimmed {
		r.URL.Path, r.URL.RawPath = "/", ""
		r.RequestURI = ""
	}
	if len(r.URL.RawQuery) > trimmed {
		r.URL.RawQuery = ""
		r.RequestURI = ""
	}
}

// keptOfRefused are the headers that say in which shape a refusal is answered.
var keptOfRefused = map[string]bool{
	"Accept-Encoding": true, "Content-Encoding": true, "Content-Type": true,
	"Connect-Accept-Encoding": true, "Connect-Content-Encoding": true, "Connect-Protocol-Version": true, "Connect-Timeout-Ms": true,
	"Grpc-Accept-Encoding": true, "Grpc-Encoding": true, "Grpc-Timeout": true, "Te": true,
}

// answerOf is the answer behind w, or nil.
func answerOf(w http.ResponseWriter) *answer {
	for {
		switch v := w.(type) {
		case *answer:
			return v
		case hijackable:
			return v.answer
		case interface{ Unwrap() http.ResponseWriter }:
			w = v.Unwrap()
		default:
			return nil
		}
	}
}

// fixAnswer gives the answer of w, and the rest of its request's body, a fixed time from now.
func fixAnswer(w http.ResponseWriter) {
	a := answerOf(w)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fixed || a.taken {
		return
	}
	a.fixed = true
	now := time.Now()
	// The body is given up at half of the time, so that the answer, which HTTP/1.1 writes after it, has the other half. A writer that
	// has no deadlines (a test's recorder) has no connection to hold either.
	_ = a.rc.SetWriteDeadline(earlier(now.Add(a.refusal), a.host))
	_ = a.rc.SetReadDeadline(now.Add(a.refusal / 2))
}

// earlier is the earlier of d and host, where a zero host is no deadline.
func earlier(d, host time.Time) time.Time {
	if !host.IsZero() && host.Before(d) {
		return host
	}
	return d
}

// answer gives every write and flush the answer's time to be taken: an answer that makes progress goes on, and so does one whose
// handler waits for something to say. The time is kept by a timer of its own, which is cheap to start and stop; a deadline on the
// stream is a message to the connection's serve loop each time, and calls on one connection waited for each other there.
type answer struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
	refusal time.Duration
	piece   int // the most that is written under one deadline
	// HTTP/1.x: before it writes, and after the handler returned, net/http reads what is left of the request's body, so the
	// answer's time holds for that read too.
	http1    bool
	hostRead time.Time // the end of the server's own ReadTimeout; zero: none

	mu    sync.Mutex
	fixed bool      // a refusal: one deadline for all of it
	done  bool      // the handler returned
	taken bool      // the handler took the connection over: it is the host's, and no deadline of the answer is set on it
	host  time.Time // the deadline the handler set itself
	due   time.Time // when the write in progress is late; zero: none is in progress
	timer *time.Timer
}

// Unwrap is what [http.ResponseController] follows for what the answer does not do itself.
func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// begin takes the server's own deadline off the stream, which is for what it answers itself.
func (a *answer) begin() {
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = a.rc.SetWriteDeadline(a.host)
}

func (a *answer) arm() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fixed {
		return
	}
	a.due = time.Now().Add(a.timeout)
	if a.timer == nil {
		a.timer = time.AfterFunc(a.timeout, a.late)
	} else {
		a.timer.Reset(a.timeout)
	}
}

func (a *answer) disarm() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.due = time.Time{}
	if a.timer != nil {
		a.timer.Stop()
	}
}

// late ends the answer whose write made no progress in time: a deadline in the past ends the stream, or the HTTP/1.1 connection.
func (a *answer) late() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done || a.taken || a.fixed || a.due.IsZero() || time.Now().Before(a.due) {
		return
	}
	_ = a.rc.SetWriteDeadline(time.Unix(1, 0))
	if a.http1 {
		_ = a.rc.SetReadDeadline(time.Unix(1, 0))
	}
}

// end gives what is left, which the server writes after the handler returned, one more deadline, and over HTTP/1.x the rest of
// the request's body that the server reads then. The server clears them for the next request.
func (a *answer) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.fixed && !a.taken {
		due := time.Now().Add(a.timeout)
		_ = a.rc.SetWriteDeadline(earlier(due, a.host))
		if a.http1 {
			_ = a.rc.SetReadDeadline(earlier(due, a.hostRead))
		}
	}
}

// over says that the writer of the request is not to be touched again.
func (a *answer) over() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = true
	if a.timer != nil {
		a.timer.Stop()
	}
}

// SetWriteDeadline keeps a deadline the handler sets: the answer has the earlier of it and its own.
func (a *answer) SetWriteDeadline(t time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = t
	if a.fixed {
		return nil
	}
	return a.rc.SetWriteDeadline(t)
}

// SetReadDeadline is that of the stream or of the HTTP/1.x connection. A connection that the handler took over is left alone: the
// timer that ends the reading of a call with a deadline ([stoppedBody]) may still run while the handler has it.
func (a *answer) SetReadDeadline(t time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.taken {
		return http.ErrHijacked
	}
	return a.rc.SetReadDeadline(t)
}

func (a *answer) Write(p []byte) (n int, err error) {
	for {
		piece := p[:min(len(p), a.piece)]
		a.arm()
		m, err := a.ResponseWriter.Write(piece)
		a.disarm()
		n += m
		p = p[len(piece):]
		if err != nil || len(p) == 0 {
			return n, err
		}
	}
}

// Flush is [http.Flusher], which Connect needs for a stream.
func (a *answer) Flush() { _ = a.FlushError() }

// FlushError is what [http.ResponseController] flushes with.
func (a *answer) FlushError() error {
	a.arm()
	defer a.disarm()
	return a.rc.Flush()
}

// hijackable is the answer of an HTTP/1.1 request, whose connection a handler may take over.
type hijackable struct{ *answer }

// From a successful Hijack on, the connection is the host's: net/http clears its deadlines, and nothing here sets one again. The
// lock is held so that no timer of the request acts in between.
func (h hijackable) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = h.rc.SetWriteDeadline(time.Time{})
	c, rw, err := h.rc.Hijack()
	if err == nil {
		h.taken = true
	}
	return c, rw, err
}
