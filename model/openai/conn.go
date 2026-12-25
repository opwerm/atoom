package openai

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"time"
)

// listenAfter is a connection that is not read before something was written to it or it was closed. net/http reads a connection
// as soon as it has one, and when a server writes before the request, the transport prints the server's bytes to the standard
// logger. Held back, they are read as the start of the answer to the request.
type listenAfter struct {
	net.Conn
	once sync.Once
	open chan struct{}
}

func newListenAfter(c net.Conn) *listenAfter { return &listenAfter{Conn: c, open: make(chan struct{})} }

func (c *listenAfter) release() { c.once.Do(func() { close(c.open) }) }

// Read waits for the first Write or Close.
func (c *listenAfter) Read(p []byte) (int, error) {
	<-c.open
	return c.Conn.Read(p)
}

// Write releases the reader before it writes: a server may answer before it took the whole request.
func (c *listenAfter) Write(p []byte) (int, error) {
	c.release()
	return c.Conn.Write(p)
}

// Close releases the reader, which then finds the connection closed.
func (c *listenAfter) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// held is dial with its connection held back.
func held(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return newListenAfter(c), nil
	}
}

const handshakeTimeout = 30 * time.Second

// heldTLS dials, does the TLS handshake and holds the TLS connection back: the handshake reads, so the wrap cannot be below it.
// The transport then sees no TLS connection, so what it would do for one is done here: the certificate is checked against the
// host of the address and the handshake has its own time limit. HTTP/1.1 alone is offered, as the transport speaks no other.
func heldTLS(dial dialFunc, config *tls.Config) dialFunc {
	return held(func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		raw, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		c := config.Clone()
		c.ServerName, c.NextProtos = host, []string{"http/1.1"}
		conn := tls.Client(raw, c)
		ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		defer cancel()
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	})
}
