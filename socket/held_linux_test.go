package socket_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"time"

	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// What a connection is held to, and what is left alone.

// takingOver answers /plain, and takes the connection of every other request over: after a while in the handler it says so, and
// from then on, the handler gone, a goroutine of its own sends back each line.
func takingOver(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/plain" {
			return
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_, _ = rw.Discard(int(r.ContentLength)) // the body, which arrived with the head
		time.Sleep(time.Second)                 // past the deadline of the call
		_, _ = rw.WriteString("taken\n")
		_ = rw.Flush()
		go func() {
			defer func() { _ = c.Close() }()
			for {
				line, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				_, _ = rw.WriteString(line)
				if rw.Flush() != nil {
					return
				}
			}
		}()
	})
}

// stays takes c over with a request, and expects it to answer long after every limit of an answer, of a call and of an idle
// connection.
func stays(t *testing.T, name string, c net.Conn) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(c)
	// A first request on the same connection, after which it is idle for a moment.
	_, _ = io.WriteString(c, "POST /plain HTTP/1.1\r\nHost: a\r\nAuthorization: Bearer ns/name\r\nContent-Length: 0\r\n\r\n")
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	_ = res.Body.Close()
	_, _ = io.WriteString(c, "POST /take HTTP/1.1\r\nHost: a\r\nAuthorization: Bearer ns/name\r\n"+
		"Connect-Timeout-Ms: 300\r\nContent-Length: 2\r\n\r\n{}")
	if line, err := br.ReadString('\n'); line != "taken\n" {
		t.Fatalf("%s: %q, %v", name, line, err)
	}
	time.Sleep(2 * time.Second)
	_, _ = io.WriteString(c, "still\n")
	if line, err := br.ReadString('\n'); line != "still\n" {
		t.Errorf("%s: the connection that was taken over: %q, %v", name, line, err)
	}
}

func TestAConnectionThatAHandlerTakesOverIsItsOwn(t *testing.T) {
	// Cleanup, not defer: the old values come back after the servers have stopped.
	t.Cleanup(socket.SetIdleTimeout(500 * time.Millisecond))
	t.Cleanup(socket.SetPlaceLimits(time.Hour, time.Minute))
	const answer = 500 * time.Millisecond

	ca := sockettest.NewCA(t, "atoom test CA")
	cfg := socket.TLSConfig{
		Listen: "127.0.0.1:0", Authenticator: fakeAuth{}, Allow: socket.AllowCaller(admitAll),
		AnswerTimeout: answer, MaxUnaccepted: 1, AcceptTimeout: -1,
	}
	cfg.CertFile, cfg.KeyFile = ca.ServerFiles(t, "127.0.0.1")
	b, err := socket.ListenTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serveBound(t, b, takingOver(t))
	n := network{addr: b.Addr().String(), ca: ca}
	c := n.http1(t)
	stays(t, "the network listener", c)
	// Its place is free: the only place there is goes to the next one.
	next := n.from(t, "127.0.0.1")
	_ = next.SetDeadline(time.Now().Add(20 * time.Second))
	n.secured(t, next, "http/1.1")

	sock := shortDir(t) + "/s"
	u, err := socket.Listen(socket.Config{Socket: sock, AnswerTimeout: answer})
	if err != nil {
		t.Fatal(err)
	}
	serveBound(t, u, takingOver(t))
	uc, err := (&net.Dialer{}).DialContext(context.Background(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = uc.Close() }()
	stays(t, "a UNIX socket", uc)
}

// closeSeen is a listener that says when the server closes one of its connections.
type closeSeen struct {
	net.Listener
	closed chan struct{}
	once   *sync.Once
}

func (l closeSeen) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return seenConn{c, l}, nil
}

type seenConn struct {
	net.Conn
	l closeSeen
}

func (c seenConn) NetConn() net.Conn { return c.Conn }

func (c seenConn) Close() error {
	c.l.once.Do(func() { close(c.l.closed) })
	return c.Conn.Close()
}

// A peer that opens its windows wide and then takes no byte: ending the stream cannot be written to it, so the connection ends.
func TestAConnectionThatTakesNoByteIsClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := closeSeen{Listener: ln, closed: make(chan struct{}), once: new(sync.Once)}
	n := limitsTLS(t, socket.TLSConfig{Listener: seen, AnswerTimeout: time.Second}, nil)
	d := &net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
	}}
	c, err := tls.DialWithDialer(d, "tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	wide := binary.BigEndian.AppendUint32([]byte{0, 4}, 1<<31-1)
	frames := append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), h2Frame(typeSettings, 0, 0, wide)...)
	frames = append(frames, h2Frame(typeWindow, 0, 0, binary.BigEndian.AppendUint32(nil, 1<<30))...)
	frames = append(frames, request(1, "/raw", "ns/name", 0, nil, true)...)
	if _, err := c.Write(frames); err != nil {
		t.Fatal(err)
	}
	select {
	case <-seen.closed:
	case <-time.After(30 * time.Second): // the answer's time, and 5 s for the alert of TLS
		t.Fatal("the connection is kept")
	}
}

// A small answer is all written when the handler returns, and what the server sends after that has a time too.
func TestASmallAnswerThatIsNotTakenIsEnded(t *testing.T) {
	const limit = time.Second
	for name, p := range map[string]*peer{
		"the network listener": limitsTLS(t, socket.TLSConfig{AnswerTimeout: limit}, nil).peer(t, 0),
		"a UNIX socket":        unixPeer(t, limitsUnix(t, socket.Config{AnswerTimeout: limit}), 0),
	} {
		p.write(t, request(1, unaryPath, "ns/name", 0, []byte("{}"), true))
		waitFor(t, name+": the stream ended", 20*time.Second, func() bool { return p.resets.Load() == 1 })
		if n := p.data.Load(); n != 0 {
			t.Errorf("%s: %d bytes sent through a closed window", name, n)
		}
	}
}

func TestAnIdleHTTP2ConnectionIsToldToLeave(t *testing.T) {
	t.Cleanup(socket.SetIdleTimeout(300 * time.Millisecond))
	n := serveTLS(t, socket.TLSConfig{})
	c := tlsTo(t, n, "h2")
	if _, err := c.Write(append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), h2Frame(typeSettings, 0, 0, nil)...)); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	told := false
	head := make([]byte, 9)
	for {
		if _, err := io.ReadFull(c, head); err != nil {
			if err != io.EOF {
				t.Errorf("the end of the connection: %v", err)
			}
			break
		}
		body := make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
		if _, err := io.ReadFull(c, body); err != nil {
			t.Fatal(err)
		}
		if head[3] == typeGoAway && len(body) >= 8 && binary.BigEndian.Uint32(body[4:]) == 0 {
			told = true
		}
	}
	if !told {
		t.Error("the connection was closed without a GOAWAY")
	}
}
