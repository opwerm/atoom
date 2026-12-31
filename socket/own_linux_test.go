package socket_test

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/socket"
)

// What the server answers by itself ends in the time of a refusal too.

// block is a header block of one request.
func block(method, path string, extra ...string) []byte {
	h := literal(nil, ":method", method)
	h = literal(h, ":scheme", "https")
	h = literal(h, ":path", path)
	h = literal(h, ":authority", "localhost")
	for pair := range slices.Chunk(extra, 2) {
		h = literal(h, pair[0], pair[len(pair)-1])
	}
	return h
}

// headers are the frames of one header block: HEADERS and as many CONTINUATION as it needs.
func headers(id uint32, h []byte, end bool) []byte {
	var out []byte
	kind, flags := byte(typeHeaders), byte(0)
	if end {
		flags = flagEndStream
	}
	for first := true; first || len(h) > 0; first = false {
		n := min(len(h), 16000)
		f := flags
		if n == len(h) {
			f |= flagEndHeaders
		}
		out = append(out, h2Frame(kind, f, id, h[:n])...)
		h, kind, flags = h[n:], typeContinuation, 0
	}
	return out
}

func TestAnAnswerOfTheServerItselfEnds(t *testing.T) {
	t.Cleanup(socket.SetRefusalTimeout(time.Second)) // put back once the server has stopped
	// Longer than the test: only the time of a refusal ends these.
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: time.Minute, AcceptTimeout: -1}, nil)
	long := strings.Repeat("a", 20000)
	for name, req := range map[string][]byte{
		"headers over the limit":  headers(1, block("POST", unaryPath, "x-a", long, "x-b", long), true),
		"a te the server rejects": headers(1, block("POST", unaryPath, "te", "gzip"), true),
		"an incomplete request":   headers(1, block("OPTIONS", "*"), false),
	} {
		p := n.peer(t, 0)
		p.write(t, req)
		waitFor(t, name+": the stream ended", 10*time.Second, func() bool { return p.resets.Load()+p.ended.Load() > 0 })
	}
	c, err := tls.Dial("tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "OPTIONS * HTTP/1.1\r\nHost: a\r\nContent-Length: 100\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	answer, err := io.ReadAll(c)
	// It is the guard that answers, as it answers any call with no token and a method other than POST.
	if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 405 ") {
		t.Errorf("an incomplete request over HTTP/1.1: %q, %v", answer, err)
	}
}

func TestHTTP1AnswersOfTheServerThatAreNotReadEnd(t *testing.T) {
	t.Cleanup(socket.SetRefusalTimeout(time.Second))
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: time.Minute, AcceptTimeout: -1}, nil)
	d := &net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
	}}
	c, err := tls.DialWithDialer(d, "tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	chunk := []byte(strings.Repeat("OPTIONS * HTTP/1.1\r\nHost: a\r\n\r\n", 500))
	// The server stops reading when its answers are not taken, then closes: a write here fails for that, not for its own deadline.
	_ = c.SetWriteDeadline(time.Now().Add(30 * time.Second))
	for {
		if _, err = c.Write(chunk); err != nil {
			break
		}
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		t.Error("the connection was kept")
	}
}
