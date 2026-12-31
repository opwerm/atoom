package socket

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

// signalRead closes reading at the first Read.
type signalRead struct {
	net.Conn
	once    *sync.Once
	reading chan struct{}
}

func (c signalRead) Read(p []byte) (int, error) {
	c.once.Do(func() { close(c.reading) })
	return c.Conn.Read(p)
}

// A request that arrives while the idle time of its connection runs out is not cut: the order is forced here by a connection
// whose protocol is known only once its handshake, held back, is over. It depends on time: the order is forced by waits of
// 200 ms, and on a machine too slow for them the test passes without showing anything.
func TestARequestThatArrivesAsTheIdleTimeEndsIsNotCut(t *testing.T) {
	s := httptest.NewTLSServer(http.NotFoundHandler())
	certs := s.TLS.Certificates
	s.Close()
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	reading := make(chan struct{})
	tc := tls.Server(signalRead{server, new(sync.Once), reading}, &tls.Config{Certificates: certs, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13})
	defer func() { _ = server.Close() }()
	go func() { _ = tc.Handshake() }()
	<-reading
	i := &idleCloser{after: time.Millisecond, timers: map[net.Conn]*time.Timer{}}
	i.state(tc, http.StateIdle)
	time.Sleep(200 * time.Millisecond) // the idle time is over, and the closer waits for the protocol
	arrived := make(chan struct{})
	go func() {
		defer close(arrived)
		i.state(tc, http.StateActive)
	}()
	select {
	case <-arrived:
	case <-time.After(200 * time.Millisecond): // it waits for the closer
	}
	peer := tls.Client(client, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}) //nolint:gosec // a test's own pipe
	_ = client.SetDeadline(time.Now().Add(3 * goAwayGrace))
	if err := peer.Handshake(); err != nil {
		t.Fatal(err)
	}
	_, err := io.Copy(io.Discard, peer)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the connection of a request was closed: %v", err)
	}
	<-arrived
}
