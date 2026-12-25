package socket

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
)

// A Bound is a listener that is made and does not serve yet: [Listen] and [ListenTLS] return one. A program with several servers binds
// every one of them first, and serves only when none failed, so that a part of it never answers while another could not start. A
// connection made before [Bound.Serve] waits in the listener's queue. A Bound serves once, or is closed.
type Bound struct {
	addr  net.Addr
	serve func(ctx context.Context, path string, h http.Handler) error
	close func() error
	used  atomic.Bool
}

// Addr is the address the listener is bound to: the port that was chosen, for a configuration that asked for port 0.
func (b *Bound) Addr() net.Addr { return b.addr }

// Serve serves h at path on the listener, as [Serve] and [ServeTLS] do, and returns when ctx ends. It closes the listener (and removes
// the file of a UNIX socket) before it returns. A second call, or a call after Close, is an error.
func (b *Bound) Serve(ctx context.Context, path string, h http.Handler) error {
	if b.used.Swap(true) {
		return errors.New("socket: a Bound serves once")
	}
	return b.serve(ctx, path, h)
}

// Close gives up a listener that does not serve, and removes the file of a UNIX socket. After Serve, and a second time, it does nothing:
// end the context of Serve instead.
func (b *Bound) Close() error {
	if b.used.Swap(true) {
		return nil
	}
	return b.close()
}
