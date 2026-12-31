package socket

import (
	"container/list"
	"context"
	"crypto/tls"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// A connection of the network listener is not accepted until a first call on it has passed the authenticator and the Allow rule.
const (
	// DefaultMaxUnaccepted is how many connections may be not accepted at once, unless TLSConfig.MaxUnaccepted says otherwise.
	DefaultMaxUnaccepted = 64
	// DefaultAcceptTimeout is how long a connection may stay not accepted, unless TLSConfig.AcceptTimeout says otherwise.
	DefaultAcceptTimeout = 10 * time.Second

	gateLogEvery = 10 * time.Second
	// callsOfOne is how many calls of a connection that is not accepted are examined at once, the refused ones included: a
	// call that its client gave up, and that came to no verdict, makes room again. The refused call that is the last of them
	// ends the connection.
	callsOfOne = 16
	// notExamined is the message of the answer to a call that is not examined because its connection is at its end.
	notExamined = "not examined: try again on a new connection"
	// bytesOfOne is what is read of a connection that is not accepted, its TLS handshake included.
	bytesOfOne = 256 << 10
	// The line in front of the places holds at most waitingPerPlace connections for each place and no more than the limit of
	// open files of the process divided by lineShareOfFiles, and it never holds less than lineAtLeast. When that limit cannot
	// be read, it holds at most lineUnread.
	waitingPerPlace  = 8
	lineShareOfFiles = 4
	lineAtLeast      = 16
	lineUnread       = 256
)

// Variables for the tests.
var (
	// placeHold is how long a connection keeps its place before it may be closed to make room for another.
	placeHold = 2 * time.Second
	// checkAllowance is the most that the checking of its calls adds to the time a connection has to be accepted.
	checkAllowance = 30 * time.Second
)

// gate is the listener that holds the connections that are not accepted yet.
type gate struct {
	net.Listener
	max     int           // 0: no limit
	length  int           // the most connections that wait in the line
	timeout time.Duration // 0: none
	log     *slog.Logger

	mu      sync.Mutex
	waiting list.List // of *gated, the oldest first
	closed  int       // since the last line of the log
	logged  time.Time
	// leaving counts the connections that are closed and not accepted while calls of theirs still run. No connection gets a
	// place while there are max of them.
	leaving int
	done    bool          // the listener is closed
	changed chan struct{} // closed and set to nil when something that a waiting Accept looks at changes; nil while none waits

	// The line in front of the places, when their number is limited: take puts every connection of the system into it, and
	// Accept gives the places out of it. A connection in the line has nothing read of it and no goroutine of its own.
	line      list.List // of *queued, the first that came first
	inLine    map[netip.Prefix]int
	lineTimer *time.Timer // for the first one of the line; nil while none is needed
	taking    bool        // take runs
	failed    error       // what ended take

	unsent sync.Once // one warning for a listener whose connections do not take the limit of unsent bytes
}

// queued is a connection that waits in the line for a place.
type queued struct {
	c    net.Conn
	from netip.Prefix
	came time.Time
}

// gated is one connection of a gate.
type gated struct {
	net.Conn
	g        *gate
	from     netip.Prefix // the address, for IPv6 its /64; the zero value for what has none
	accepted atomic.Bool
	refusals atomic.Int32
	read     atomic.Int64 // bytes, until it is accepted

	admitted chan struct{} // closed once it is accepted
	spent    chan struct{} // closed at its last refused call
	freed    chan struct{} // closed and replaced when a call makes room; guarded by g.mu
	gone     chan struct{} // closed with the connection

	// Guarded by g.mu; place is nil once the connection waits no more.
	place     *list.Element
	placed    time.Time // when it got its place
	timer     *time.Timer
	checking  int           // the calls that the authenticator or the rule has now
	checkFrom time.Time     // since when checking is not 0
	checked   time.Duration // how long it was not 0, before that
	calls     int           // the calls examined or waiting to be, while it is not accepted
	running   int           // the calls in the guard or behind it that began before it was accepted
	shut      bool
	leaving   bool // counted in g.leaving

	// Guarded by dmu: the read deadline, which a Read that is paused keeps too.
	dmu      sync.Mutex
	deadline time.Time
	moved    chan struct{} // closed and replaced when deadline is set

	once sync.Once
	err  error
}

// newGate wraps ln with the limits of a configuration: 0 is the default, a negative value is off. The limits of the calls and of
// the bytes of a connection that is not accepted hold with both off. An accept of ln that fails for the moment is tried again.
func newGate(ln net.Listener, places int, timeout time.Duration, log *slog.Logger) net.Listener {
	if places == 0 {
		places = DefaultMaxUnaccepted
	}
	if timeout == 0 {
		timeout = DefaultAcceptTimeout
	}
	files, read := openFiles()
	return &gate{
		Listener: newSteady(ln, log), max: clamp(places), length: lineLength(clamp(places), files, read), timeout: clamp(timeout),
		log: log, inLine: map[netip.Prefix]int{},
	}
}

// lineLength is the size of the line for places in a process that may have files open; read is false when that is not known.
func lineLength(places int, files uint64, read bool) int {
	most := uint64(lineUnread)
	if read {
		most = files / lineShareOfFiles
	}
	want := uint64(min(places, math.MaxInt32)) * waitingPerPlace //nolint:gosec // places is not negative
	return int(max(min(want, most, math.MaxInt32), lineAtLeast))
}

// clamp makes a setting that is off 0.
func clamp[T int | time.Duration](v T) T { return max(v, 0) }

// Accept returns the next connection that has a place. With a limit of the places, the connections of the system are taken at
// once into a line, and a place goes to the address of the line that holds the fewest places, among equal ones to the connection
// that came first. There is no place while all are taken and none may be closed, and while as many connections as there are
// places are leaving.
func (g *gate) Accept() (net.Conn, error) {
	n, err := g.accept()
	if err != nil {
		return nil, err
	}
	if !limitUnsent(n.Conn) {
		g.unsent.Do(func() {
			g.log.Warn("a connection of the listener does not let its unsent bytes be limited; an HTTP/1.1 client that reads slowly may be cut off")
		})
	}
	return n, nil
}

func (g *gate) accept() (*gated, error) {
	if g.max > 0 {
		return g.next()
	}
	c, err := g.Listener.Accept()
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		_ = c.Close()
		return nil, g.closedError()
	}
	return g.place(c, origin(c.RemoteAddr())), nil
}

func (g *gate) closedError() error {
	return &net.OpError{Op: "accept", Net: "tcp", Addr: g.Addr(), Err: net.ErrClosed}
}

// place gives c a place: from now on its time to be accepted runs. g.mu is held.
func (g *gate) place(c net.Conn, from netip.Prefix) *gated {
	n := &gated{
		Conn: c, g: g, from: from, placed: time.Now(),
		admitted: make(chan struct{}), spent: make(chan struct{}), freed: make(chan struct{}), gone: make(chan struct{}), moved: make(chan struct{}),
	}
	n.place = g.waiting.PushBack(n)
	if g.timeout > 0 {
		n.timer = time.AfterFunc(g.timeout, func() { g.timeUp(n) })
	}
	return n
}

// next gives a place to a connection of the line, and waits while the line is empty or there is no place.
func (g *gate) next() (*gated, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.taking && !g.done {
		g.taking = true
		go g.take()
	}
	for {
		switch {
		case g.done:
			return nil, g.closedError()
		case g.failed != nil:
			return nil, g.failed
		}
		now := time.Now()
		var next time.Time // when a connection that holds a place may be closed
		if g.line.Len() > 0 && g.leaving < g.max {
			if g.waiting.Len() < g.max {
				q := g.unline(g.first())
				return g.place(q.c, q.from), nil
			}
			out, at := g.choose(now)
			if out != nil {
				g.remove(out)
				g.shed(out, g.count(out.from))
				continue
			}
			next = at
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		var due <-chan time.Time
		if !next.IsZero() {
			due = time.After(next.Sub(now))
		}
		select {
		case <-changed:
		case <-due:
		}
		g.mu.Lock()
	}
}

// take takes the connections of the system into the line, until the listener is closed or fails.
func (g *gate) take() {
	for {
		c, err := g.Listener.Accept()
		if err != nil {
			g.fail(err)
			return
		}
		if !g.queue(c) {
			return
		}
	}
}

// queue puts c into the line. When the line is over its length, the newest connection of the address that has the most in the
// line is closed. It is false, and c closed, when the listener is closed.
func (g *gate) queue(c net.Conn) bool {
	g.mu.Lock()
	if g.done {
		g.mu.Unlock()
		_ = c.Close()
		return false
	}
	q := &queued{c: c, from: origin(c.RemoteAddr()), came: time.Now()}
	if g.line.Len() == 0 {
		g.wake() // a longer line changes nothing for a waiting Accept
	}
	g.line.PushBack(q)
	g.inLine[q.from]++
	if g.timeout > 0 && g.lineTimer == nil {
		g.lineTimer = time.AfterFunc(g.timeout, g.lineTime)
	}
	var out *queued
	var line func()
	// The connections for which a place is free, and that Accept has not fetched yet, do not count against the length.
	free := 0
	if g.leaving < g.max {
		free = max(g.max-g.waiting.Len(), 0)
	}
	if g.line.Len() > g.length+free {
		out = g.unline(g.newestOfTheMost())
		line = g.count(out.from)
	}
	g.mu.Unlock()
	if out != nil {
		_ = out.c.Close()
	}
	if line != nil {
		line()
	}
	return true
}

// first is the connection of the line that the next place goes to. g.mu is held, and the line is not empty.
func (g *gate) first() (best *list.Element) {
	held, _ := g.held()
	least := 0
	for e := g.line.Front(); e != nil; e = e.Next() {
		if n := held[e.Value.(*queued).from]; best == nil || n < least {
			best, least = e, n
			if least == 0 {
				break
			}
		}
	}
	return best
}

// newestOfTheMost is the newest connection of the line among those of the addresses that have the most in it. g.mu is held, and
// the line is not empty.
func (g *gate) newestOfTheMost() *list.Element {
	most := 0
	for _, n := range g.inLine {
		most = max(most, n)
	}
	e := g.line.Back()
	for g.inLine[e.Value.(*queued).from] < most {
		e = e.Prev()
	}
	return e
}

// unline takes a connection out of the line. g.mu is held.
func (g *gate) unline(e *list.Element) *queued {
	q := g.line.Remove(e).(*queued)
	if g.inLine[q.from]--; g.inLine[q.from] == 0 {
		delete(g.inLine, q.from)
	}
	return q
}

// lineTime closes the connections that have waited in the line for the time a connection has to be accepted.
func (g *gate) lineTime() {
	g.mu.Lock()
	var out []net.Conn
	var line func()
	now := time.Now()
	for e := g.line.Front(); e != nil && !now.Before(e.Value.(*queued).came.Add(g.timeout)); e = g.line.Front() {
		q := g.unline(e)
		out = append(out, q.c)
		if l := g.count(q.from); l != nil {
			line = l
		}
	}
	if e := g.line.Front(); e != nil {
		g.lineTimer.Reset(e.Value.(*queued).came.Add(g.timeout).Sub(now))
	} else {
		g.lineTimer = nil
	}
	g.mu.Unlock()
	for _, c := range out {
		_ = c.Close()
	}
	if line != nil {
		line()
	}
}

// empty takes every connection out of the line, to be closed without g.mu, which is held.
func (g *gate) empty() (out []net.Conn) {
	for e := g.line.Front(); e != nil; e = g.line.Front() {
		out = append(out, g.unline(e).c)
	}
	if g.lineTimer != nil {
		g.lineTimer.Stop()
		g.lineTimer = nil
	}
	return out
}

// fail ends the line with the error that ended take. It is given for every Accept from now on: it is never one that a server
// tries again after.
func (g *gate) fail(err error) {
	g.mu.Lock()
	g.failed = err
	out := g.empty()
	g.wake()
	g.mu.Unlock()
	for _, c := range out {
		_ = c.Close()
	}
}

// shed closes out and writes line, without g.mu, which is held before and after.
func (g *gate) shed(out *gated, line func()) {
	g.mu.Unlock()
	defer g.mu.Lock()
	_ = out.Close()
	if line != nil {
		line()
	}
}

// wake ends a wait of admit. g.mu is held.
func (g *gate) wake() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

// Close closes the listener below and the connections of the line, and ends a wait of Accept.
func (g *gate) Close() error {
	g.mu.Lock()
	g.done = true
	out := g.empty()
	g.wake()
	g.mu.Unlock()
	for _, c := range out {
		_ = c.Close()
	}
	return g.Listener.Close()
}

// choose is the connection to close to make room: one that was not accepted for a while. While there is none yet it says when
// there may be one, and the zero time when only a change can free a place. g.mu is held.
func (g *gate) choose(now time.Time) (out *gated, next time.Time) {
	held, _ := g.held()
	most := 0
	for e := g.waiting.Front(); e != nil; e = e.Next() {
		if w := e.Value.(*gated); w.checking == 0 && held[w.from] > most {
			out, most = w, held[w.from]
		}
	}
	if out != nil && now.Before(out.placed.Add(placeHold)) {
		return nil, out.placed.Add(placeHold)
	}
	return out, time.Time{}
}

// timeUp closes n if the time it has to be accepted is over: the timeout of the gate, and the time its calls were being checked,
// at most checkAllowance of that.
func (g *gate) timeUp(n *gated) {
	g.mu.Lock()
	if n.place == nil {
		g.mu.Unlock()
		return
	}
	now, checked := time.Now(), n.checked
	if n.checking > 0 {
		checked += now.Sub(n.checkFrom)
	}
	if end := n.placed.Add(g.timeout + min(checked, checkAllowance)); now.Before(end) {
		n.timer.Reset(end.Sub(now))
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	g.expire(n)
}

// check counts a call that the authenticator or the rule has, and returns the function that says they are done with it.
func (n *gated) check() (end func()) {
	if n.accepted.Load() {
		return func() {}
	}
	n.g.mu.Lock()
	if n.checking == 0 {
		n.checkFrom = time.Now()
	}
	n.checking++
	n.g.mu.Unlock()
	return func() {
		n.g.mu.Lock()
		defer n.g.mu.Unlock()
		n.checking--
		if n.checking == 0 {
			n.checked += time.Since(n.checkFrom)
			n.g.wake()
		}
	}
}

func (g *gate) held() (held map[netip.Prefix]int, most int) {
	held = make(map[netip.Prefix]int, g.waiting.Len())
	for e := g.waiting.Front(); e != nil; e = e.Next() {
		from := e.Value.(*gated).from
		held[from]++
		most = max(most, held[from])
	}
	return held, most
}

// count counts a connection of the address from that the gate closes, and returns the line of the log when one is due. g.mu is
// held.
func (g *gate) count(from netip.Prefix) func() {
	g.closed++
	if time.Since(g.logged) < gateLogEvery {
		return nil
	}
	closed := g.closed
	g.closed, g.logged = 0, time.Now()
	held, _ := g.held()
	for f, n := range g.inLine {
		held[f] += n
	}
	for f, n := range held {
		if n > held[from] {
			from = f
		}
	}
	return func() {
		g.log.Info("connections with no accepted call were closed", "closed", closed, "most_from", from.String())
	}
}

// remove takes n out of the ones that wait. g.mu is held.
func (g *gate) remove(n *gated) bool {
	if n.place == nil {
		return false
	}
	g.waiting.Remove(n.place)
	n.place = nil
	if n.timer != nil {
		n.timer.Stop()
		n.timer = nil
	}
	g.wake()
	return true
}

// expire closes n if it still waits: its time is over, or it had its last refused call.
func (g *gate) expire(n *gated) {
	var line func()
	g.mu.Lock()
	waited := g.remove(n)
	if waited {
		line = g.count(n.from)
	}
	g.mu.Unlock()
	if waited {
		_ = n.Close()
	}
	if line != nil {
		line()
	}
}

// settle counts n among the leaving ones, or no more. g.mu is held.
func (g *gate) settle(n *gated) {
	leaving := n.shut && !n.accepted.Load() && n.running > 0
	switch {
	case leaving == n.leaving:
		return
	case leaving:
		g.leaving++
	default:
		g.leaving--
		g.wake()
	}
	n.leaving = leaving
}

// begin counts a call of a connection that is not accepted, and returns the function that says it is over.
func (n *gated) begin() (end func()) {
	add := func(d int) {
		n.g.mu.Lock()
		n.running += d
		n.g.settle(n)
		n.g.mu.Unlock()
	}
	add(1)
	return func() { add(-1) }
}

// examine says whether a call of the connection goes to the authenticator. callsOfOne do at once. A later one waits until the
// connection is accepted or one of them makes room, and is not examined if the connection had its last refused call, is closed,
// or ctx ends first. A call whose client has given it up already is not examined.
func (n *gated) examine(ctx context.Context) bool {
	for {
		if n.accepted.Load() {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		n.g.mu.Lock()
		room, freed := n.calls < callsOfOne, n.freed
		if room {
			n.calls++
		}
		n.g.mu.Unlock()
		if room {
			return true
		}
		select {
		case <-n.admitted:
		case <-n.spent:
			return n.accepted.Load()
		case <-n.gone:
			return n.accepted.Load()
		case <-ctx.Done():
			return n.accepted.Load()
		case <-freed:
		}
	}
}

// giveBack makes room for another call: the one that was examined came to no verdict, and nobody waits for it.
func (n *gated) giveBack() {
	n.g.mu.Lock()
	defer n.g.mu.Unlock()
	n.calls--
	close(n.freed)
	n.freed = make(chan struct{})
}

// accept says that a call of the connection was accepted: it waits no more, for as long as it lives.
func (n *gated) accept() {
	if n.accepted.Load() {
		return
	}
	n.g.mu.Lock()
	defer n.g.mu.Unlock()
	if n.accepted.Load() {
		return
	}
	n.g.remove(n)
	n.accepted.Store(true)
	close(n.admitted)
	n.g.settle(n)
}

// Read reads at most bytesOfOne of a connection until it is accepted, then pauses until it is, is closed, or its read deadline
// passes.
func (n *gated) Read(p []byte) (int, error) {
	for !n.accepted.Load() {
		if left := bytesOfOne - n.read.Load(); left > 0 {
			got, err := n.Conn.Read(p[:min(int64(len(p)), left)])
			n.read.Add(int64(got))
			return got, err
		}
		if err := n.pause(); err != nil {
			return 0, &net.OpError{Op: "read", Net: "tcp", Source: n.LocalAddr(), Addr: n.RemoteAddr(), Err: err}
		}
	}
	return n.Conn.Read(p)
}

// pause waits for something that may let a paused Read go on.
func (n *gated) pause() error {
	n.dmu.Lock()
	deadline, moved := n.deadline, n.moved
	n.dmu.Unlock()
	var late <-chan time.Time
	if !deadline.IsZero() {
		wait := time.Until(deadline)
		if wait <= 0 {
			return os.ErrDeadlineExceeded
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		late = t.C
	}
	select {
	case <-n.admitted:
	case <-n.gone:
		return net.ErrClosed
	case <-moved:
	case <-late:
	}
	return nil
}

func (n *gated) keep(deadline time.Time) {
	n.dmu.Lock()
	n.deadline = deadline
	close(n.moved)
	n.moved = make(chan struct{})
	n.dmu.Unlock()
}

// SetReadDeadline sets the deadline of the connection below, and of a paused Read.
func (n *gated) SetReadDeadline(t time.Time) error {
	n.keep(t)
	return n.Conn.SetReadDeadline(t)
}

// SetDeadline sets both deadlines of the connection below, and that of a paused Read.
func (n *gated) SetDeadline(t time.Time) error {
	n.keep(t)
	return n.Conn.SetDeadline(t)
}

// Close closes the connection of the listener below once, whoever asks first.
func (n *gated) Close() error {
	n.once.Do(func() {
		n.g.mu.Lock()
		n.g.remove(n)
		n.shut = true
		n.g.settle(n)
		n.g.mu.Unlock()
		close(n.gone)
		n.err = n.Conn.Close()
	})
	return n.err
}

// origin is what places are counted by.
func origin(a net.Addr) netip.Prefix {
	if a == nil {
		return netip.Prefix{}
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Prefix{}
	}
	ip, bits := ap.Addr().Unmap(), 32
	if ip.Is6() {
		ip, bits = ip.WithZone(""), 64
	}
	p, err := ip.Prefix(bits)
	if err != nil {
		return netip.Prefix{}
	}
	return p
}

type gatedKey struct{}

// gatedContext puts the gate's connection behind c in the context of its requests.
func gatedContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		if n, ok := tc.NetConn().(*gated); ok {
			return context.WithValue(ctx, gatedKey{}, n)
		}
	}
	return ctx
}

// refusedCall is called for each call the guard refuses, before the answer is written; verdict is false when the authenticator
// came to none (its word is "keys", or the error of the context). Such a call whose client gave it up does not count: an
// authenticator that waits for its keys ends it so. The time of the connection to be accepted bounds how often that happens. A
// verdict counts, whether the client still waits for it or not. The last refused call a connection that is not accepted may
// have says so to the client ("Connection: close", which HTTP/2 sends as GOAWAY), and the connection is closed a
// moment later, whatever it still has open.
func refusedCall(w http.ResponseWriter, r *http.Request, verdict bool) {
	n, ok := r.Context().Value(gatedKey{}).(*gated)
	if !ok || n.accepted.Load() {
		return
	}
	if !verdict && r.Context().Err() != nil {
		n.giveBack()
		return
	}
	switch c := n.refusals.Add(1); {
	case c < callsOfOne:
		return
	case c == callsOfOne:
		close(n.spent)
		time.AfterFunc(goAwayGrace, func() { n.g.expire(n) })
	}
	w.Header().Set("Connection", "close")
}

// acceptCall is called once a call has passed the guard.
func acceptCall(ctx context.Context) {
	if n, ok := ctx.Value(gatedKey{}).(*gated); ok {
		n.accept()
	}
}
