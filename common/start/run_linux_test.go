package start_test

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"

	"atoom.id/common/start"
)

// deafAddress is an address of this host that never answers a dial: a listener with a queue of one connection, which nobody accepts,
// so that Linux drops what comes after it.
func deafAddress(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	bound, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(bound.(*syscall.SockaddrInet4).Port))
	for range 10 {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err != nil {
			return address
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	t.Fatal("the queue of the listener does not fill")
	return ""
}

// A network call that ends by the deadline of its Stop can return before the context has noted that it ended. The Stop did not
// finish all the same. Which comes first is left to chance, so it is tried many times.
func TestRunStopDialsUntilItsGraceIsOver(t *testing.T) {
	address := deafAddress(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i := range 100 {
		stopped := make(chan struct{})
		err := start.Run(ctx, 5*time.Millisecond, start.Unit{
			Name:  "a",
			Serve: func() error { <-stopped; return nil },
			Stop: func(ctx context.Context) error {
				defer close(stopped)
				conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
				if err == nil {
					_ = conn.Close()
				}
				return err
			},
		})
		if !errors.Is(err, start.ErrStopUnfinished) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
}
