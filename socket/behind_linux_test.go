package socket_test

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"atoom.id/socket"
)

// HTTP/1.1 requests that are answered before their body arrives.

func (n network) http1(t *testing.T) *tls.Conn {
	t.Helper()
	c, err := tls.Dial("tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// An answer given over HTTP/1.1 before its request is complete has its time too.
func TestAnHTTP1AnswerToAnIncompleteRequestEnds(t *testing.T) {
	done := make(chan error, 1)
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: 300 * time.Millisecond}, done)
	c := n.http1(t)
	_, _ = io.WriteString(c, "POST /raw HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer ns/name\r\nContent-Length: 100\r\n\r\n")
	select {
	case err := <-done:
		if err == nil {
			t.Error("every write succeeded with nobody reading")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the handler's write is still blocked")
	}
}

// The same after the handler has returned: the server itself waits for the body.
func TestAnHTTP1RequestAnsweredBeforeItsBodyIsEnded(t *testing.T) {
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: 300 * time.Millisecond}, nil)
	c := n.http1(t)
	_, _ = io.WriteString(c, "POST /none HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer ns/name\r\nContent-Length: 100\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, err := io.ReadAll(c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("neither an answer nor an end")
	}
}
