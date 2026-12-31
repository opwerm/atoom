package socket

import (
	"bytes"
	"errors"
	"log/slog"
	"math"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The line in front of the places.

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testGate(t *testing.T, places int, timeout time.Duration, log *slog.Logger) *gate {
	t.Helper()
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := newGate(below, places, timeout, log).(*gate)
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func dialGate(t *testing.T, g *gate) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", g.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// ended says whether the other end closes c within d.
func ended(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := c.Read(make([]byte, 1))
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

func (g *gate) lineLen() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.line.Len()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not " + what)
		}
	}
}

// accepts takes connections from g in the background, until it is closed.
func accepts(g *gate) <-chan net.Conn {
	ch := make(chan net.Conn, 100)
	go func() {
		for {
			c, err := g.Accept()
			if err != nil {
				close(ch)
				return
			}
			ch <- c
		}
	}()
	return ch
}

func TestAClosedListenerClosesItsLineAndKeepsNothing(t *testing.T) {
	before := runtime.NumGoroutine()
	g := testGate(t, 1, -1, slog.New(slog.DiscardHandler))
	got := accepts(g)
	first := dialGate(t, g)
	placed := <-got
	var waiting []net.Conn
	held := runtime.NumGoroutine()
	for range g.length {
		waiting = append(waiting, dialGate(t, g))
	}
	eventually(t, "all in the line", func() bool { return g.lineLen() == g.length })
	if now := runtime.NumGoroutine(); now > held {
		t.Errorf("%d goroutines with %d connections in the line, %d with none", now, g.length, held)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	for i, c := range waiting {
		if !ended(c, 5*time.Second) {
			t.Errorf("connection %d of the line was left open", i)
		}
	}
	if n := g.lineLen(); n != 0 {
		t.Errorf("%d in the line after Close", n)
	}
	_ = placed.Close()
	_ = first.Close()
	if _, ok := <-got; ok {
		t.Error("a connection was given out after Close")
	}
	eventually(t, "back to the goroutines of before", func() bool { return runtime.NumGoroutine() <= before })
}

func TestAConnectionWaitsInTheLineNoLongerThanTheAcceptTimeout(t *testing.T) {
	const timeout = time.Second
	var log safeBuffer
	g := testGate(t, 1, timeout, slog.New(slog.NewTextHandler(&log, nil)))
	got := accepts(g)
	dialGate(t, g)
	placed := (<-got).(*gated)
	defer placed.check()() // a call being checked: the time of the place is not over, and it is not closed for another
	begin := time.Now()
	waiting := dialGate(t, g)
	eventually(t, "in the line", func() bool { return g.lineLen() == 1 })
	// A timer that fires early closes nothing.
	g.mu.Lock()
	armed := g.lineTimer != nil
	g.mu.Unlock()
	if !armed {
		t.Fatal("no time runs for the line")
	}
	g.lineTime()
	if g.lineLen() != 1 {
		t.Fatal("closed before its time")
	}
	if !ended(waiting, 10*time.Second) {
		t.Fatal("still open")
	}
	if waited := time.Since(begin); waited < timeout {
		t.Errorf("closed after %v", waited)
	}
	eventually(t, "logged", func() bool { return strings.Contains(log.String(), "connections with no accepted call were closed") })
}

// scripted answers Accept with what it was given, one by one.
type scripted struct {
	net.Listener
	errs chan error
}

func (s scripted) Accept() (net.Conn, error) {
	select {
	case err := <-s.errs:
		return nil, err
	default:
		return s.Listener.Accept()
	}
}

func TestAnAcceptThatFailsForTheMomentIsTriedAgain(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 10)
	for _, errno := range []syscall.Errno{
		syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM,
		syscall.ECONNABORTED, syscall.ECONNRESET, syscall.EPROTO,
	} {
		errs <- &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", errno)}
	}
	var log safeBuffer
	g := newGate(scripted{below, errs}, 1, -1, slog.New(slog.NewTextHandler(&log, nil))).(*gate)
	t.Cleanup(func() { _ = g.Close() })
	dialGate(t, g)
	c, err := g.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if n := strings.Count(log.String(), "accepting a connection failed"); n != 1 {
		t.Errorf("%d lines of the log for seven failures:\n%s", n, log.String())
	}
}

func TestAnyOtherFailureOfAcceptEndsTheListener(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	broken := errors.New("broken")
	errs := make(chan error, 1)
	errs <- broken
	g := newGate(scripted{below, errs}, 1, -1, slog.New(slog.DiscardHandler)).(*gate)
	t.Cleanup(func() { _ = g.Close() })
	for range 2 {
		if _, err := g.Accept(); !errors.Is(err, broken) {
			t.Fatalf("Accept: %v", err)
		}
	}
}

func TestAFailureThatIsNotNamedEndsTheListenerForTheServerToo(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 1)
	errs <- &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EINVAL)}
	g := newGate(scripted{below, errs}, 1, -1, slog.New(slog.DiscardHandler)).(*gate)
	t.Cleanup(func() { _ = g.Close() })
	_, err = g.Accept()
	if !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Accept: %v", err)
	}
	if ne, ok := err.(net.Error); ok && ne.Temporary() { //nolint:errorlint,staticcheck // net/http asks exactly this
		t.Errorf("a server would try again after %v", err)
	}
}

func TestTheSizeOfTheLine(t *testing.T) {
	for _, c := range []struct {
		places int
		files  uint64
		read   bool
		want   int
	}{
		{64, 1 << 20, true, 512},
		{64, 1024, true, 256},
		{1000, 1 << 20, true, 8000},
		{1, 1 << 20, true, 16},
		{64, 20, true, 16},
		{64, math.MaxUint64, true, 512},
		{64, 0, false, 256},
		{4, 0, false, 32},
	} {
		if got := lineLength(c.places, c.files, c.read); got != c.want {
			t.Errorf("%d places, %d files (%v): %d, want %d", c.places, c.files, c.read, got, c.want)
		}
	}
}

// from is a connection that only says where it is from.
type from struct {
	net.Conn
	addr   net.TCPAddr
	closed bool
}

func (c *from) RemoteAddr() net.Addr { return &c.addr }
func (c *from) Close() error         { c.closed = true; return nil }

func fromAddress(n int) *from {
	return &from{addr: net.TCPAddr{IP: net.IPv4(10, byte(n>>16), byte(n>>8), byte(n)), Port: 1}} //nolint:gosec // the low bytes
}

func TestAFullLineIsSharedWhenAddressesTie(t *testing.T) {
	for _, c := range []struct {
		name      string
		addresses []int // of the connections, in the order in which they come; the last one is over the length
	}{
		{"all different: the new one", []int{1, 2, 3, 4}},
		{"two with two each", []int{1, 2, 2, 1}},
	} {
		g := testGate(t, 1, -1, slog.New(slog.DiscardHandler))
		g.length = 2 // and one connection more for the free place
		var all []*from
		for _, a := range c.addresses {
			all = append(all, fromAddress(a))
			g.queue(all[len(all)-1])
		}
		for i, conn := range all {
			if want := i == len(all)-1; conn.closed != want {
				t.Errorf("%s: connection %d closed: %v", c.name, i, conn.closed)
			}
		}
	}
}

// BenchmarkAConnectionAtAFullLine is what one accept costs when the line of 512 is full.
func BenchmarkAConnectionAtAFullLine(b *testing.B) {
	for _, c := range []struct {
		name    string
		address func(i int) int
	}{
		{"one address", func(int) int { return 1 }},
		{"all different", func(i int) int { return i }},
		// The longest search for the one to close: the address with the most has its connections at the front.
		{"the most at the front", func(i int) int {
			if i < 100 {
				return 0
			}
			return i
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			g := newGate(nil, 64, -1, slog.New(slog.DiscardHandler)).(*gate)
			g.length = 512
			i := 0
			for ; i < g.length+g.max; i++ {
				g.queue(fromAddress(c.address(i)))
			}
			for ; b.Loop(); i++ {
				g.queue(fromAddress(c.address(i)))
			}
		})
	}
	// A place is given while every address of the line holds one: the whole line is looked at.
	b.Run("a place, the whole line looked at", func(b *testing.B) {
		g := newGate(nil, 64, -1, slog.New(slog.DiscardHandler)).(*gate)
		for i := range 63 {
			g.place(fromAddress(i), origin(fromAddress(i).RemoteAddr()))
		}
		for i := range 512 {
			g.line.PushBack(&queued{from: origin(fromAddress(i % 63).RemoteAddr())})
		}
		for b.Loop() {
			g.first()
		}
	})
}
