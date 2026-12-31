package socket_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"atoom.id/socket"
)

// from dials the network listener from the loopback address ip.
func (n network) from(t *testing.T, ip string) net.Conn {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
	c, err := d.Dial("tcp", n.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// secured makes the handshake on c, for the protocol alpn.
func (n network) secured(t *testing.T, c net.Conn, alpn string) *tls.Conn {
	t.Helper()
	tc := tls.Client(c, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: poolOf(t, n.ca), NextProtos: []string{alpn}, ServerName: "127.0.0.1"})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	return tc
}

const unaccepted = "POST " + procedure + " HTTP/1.1\r\nHost: seal.example\r\nContent-Type: application/proto\r\nContent-Length: 0\r\n\r\n"

// Many connections of one address take the places of that address, not those of another.
func TestPlacesAreSharedBetweenAddresses(t *testing.T) {
	const hold = 200 * time.Millisecond
	t.Cleanup(socket.SetPlaceLimits(hold, time.Minute))
	n := serveTLS(t, socket.TLSConfig{MaxUnaccepted: 8, AcceptTimeout: time.Minute})
	other := n.from(t, "127.0.0.3") // the oldest of all
	many := make([]net.Conn, 40)
	for i := range many {
		many[i] = n.from(t, "127.0.0.2")
	}
	if !closedWithin(many[0], 5*time.Second) {
		t.Error("the oldest connection of the address with the most was kept")
	}
	time.Sleep(10 * hold) // every one of them has had its turn
	tc := n.secured(t, other, "http/1.1")
	if _, err := io.WriteString(tc, unaccepted); err != nil {
		t.Fatal(err)
	}
	_ = tc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := tc.Read(make([]byte, 1)); err != nil {
		t.Errorf("the connection of the other address: %v", err)
	}
	// The newest is never turned away.
	if closedWithin(many[len(many)-1], 300*time.Millisecond) {
		t.Error("the newest connection was closed")
	}
}

func TestAConnectionWithNoAcceptedCallEndsAfterItsTime(t *testing.T) {
	const wait = 5 * time.Second // a handshake on a loaded machine is over well before it
	n := serveTLS(t, socket.TLSConfig{AcceptTimeout: wait})
	begin := time.Now()
	silent := n.from(t, "127.0.0.1") // before the handshake
	refused := n.secured(t, n.from(t, "127.0.0.1"), "http/1.1")
	if _, err := io.WriteString(refused, unaccepted); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]net.Conn{"a silent connection": silent, "a connection with a refused call": refused} {
		if !closedWithin(c, 3*wait) {
			t.Errorf("%s was kept", name)
		}
		if open := time.Since(begin); open < wait {
			t.Errorf("%s was closed after %v", name, open)
		}
	}
}

// The test depends on time: the dial, the handshake and the head of the first call have to be over within the accept time.
func TestAnAcceptedConnectionStays(t *testing.T) {
	const wait = 5 * time.Second
	n := serveTLS(t, socket.TLSConfig{AcceptTimeout: wait, MaxUnaccepted: 2})
	// A first message that arrives slowly, longer than the time a connection has to be accepted.
	body, send := io.Pipe()
	go func() {
		for range 3 {
			time.Sleep(wait / 2)
			_, _ = send.Write([]byte(" "))
		}
		_, _ = send.Write([]byte("{}"))
		_ = send.Close()
	}()
	hc := n.dial(t, "ns/a")
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://"+n.addr+procedure, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		t.Fatalf("a slow first message: %v", err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("a slow first message: %d", res.StatusCode)
	}
	// It is not counted again: more connections than there are places, and the accepted one is still there.
	for range 8 {
		n.from(t, "127.0.0.1")
	}
	time.Sleep(2 * wait)
	if _, err := askWith(hc); err != nil {
		t.Errorf("a later call on the accepted connection: %v", err)
	}
}

func TestTheLimitsOfTheConnectionsNotAcceptedCanBeOff(t *testing.T) {
	n := serveTLS(t, socket.TLSConfig{AcceptTimeout: -1, MaxUnaccepted: -1})
	first := n.from(t, "127.0.0.1")
	for range socket.DefaultMaxUnaccepted + 8 {
		n.from(t, "127.0.0.1")
	}
	if closedWithin(first, time.Second) {
		t.Error("a connection was closed with both limits off")
	}
}

// kept is a listener that remembers its connections without keeping them alive.
type kept struct {
	net.Listener
	mu    sync.Mutex
	conns []weak.Pointer[keptConn]
}

type keptConn struct{ net.Conn }

func (k *kept) Accept() (net.Conn, error) {
	c, err := k.Listener.Accept()
	if err != nil {
		return nil, err
	}
	kc := &keptConn{c}
	k.mu.Lock()
	k.conns = append(k.conns, weak.Make(kc))
	k.mu.Unlock()
	return kc, nil
}

func (k *kept) alive() (accepted, alive int) {
	runtime.GC()
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, p := range k.conns {
		if p.Value() != nil {
			alive++
		}
	}
	return len(k.conns), alive
}

// The server holds nothing of a connection that is closed, also of one that had streams open: the idle limit is 2 minutes here.
func TestAClosedConnectionIsFree(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	k := &kept{Listener: ln}
	n := limitsTLS(t, socket.TLSConfig{Listener: k}, nil)
	const conns = 20
	for range conns {
		p := n.peer(t, 0)
		var frames []byte
		for s := range uint32(4) {
			frames = append(frames, request(2*s+1, unaryPath, "", 1000, nil, false)...)
		}
		p.write(t, frames)
		waitFor(t, "an answer", 10*time.Second, func() bool { return p.data.Load() > 0 || p.heads.Load() > 0 })
		_ = p.c.Close()
	}
	waitFor(t, "every closed connection freed", 10*time.Second, func() bool {
		accepted, alive := k.alive()
		return accepted == conns && alive == 0
	})
}
