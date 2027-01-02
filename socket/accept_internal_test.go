package socket

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func failing(errno syscall.Errno) error {
	return &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept", errno)}
}

// saysTemporary is an error of a host's own listener that says of itself that it passes.
type saysTemporary struct{}

func (saysTemporary) Error() string   { return "busy for a moment" }
func (saysTemporary) Timeout() bool   { return false }
func (saysTemporary) Temporary() bool { return true }

// serveScripted serves the UNIX socket through a listener whose first calls of Accept fail with errs, and returns a client of
// it and what serveUnix returns.
func serveScripted(t *testing.T, log *slog.Logger, errs ...error) (*http.Client, <-chan error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	below, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	queue := make(chan error, len(errs))
	for _, err := range errs {
		queue <- err
	}
	lim, err := newLimits(0, 0, 0, DefaultMaxConcurrentStreams)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveUnix(ctx, Config{Socket: path, Logger: log}, scripted{below, queue}, socketFile{path: path}, 1<<20, lim, DefaultShutdownGrace, "/x/", http.NotFoundHandler())
	}()
	t.Cleanup(cancel)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}, done
}

// The UNIX socket goes on after the same failures as the network listener, those that net/http alone would not try again after
// included.
func TestTheUnixSocketTriesAnAcceptThatFailsForTheMomentAgain(t *testing.T) {
	var log safeBuffer
	errs := []error{
		failing(syscall.EMFILE), failing(syscall.ENFILE), failing(syscall.ENOBUFS), failing(syscall.ENOMEM),
		failing(syscall.ECONNABORTED), failing(syscall.ECONNRESET), failing(syscall.EPROTO), failing(syscall.ENETDOWN),
		failing(syscall.ENOPROTOOPT), failing(syscall.EHOSTDOWN), failing(syscall.EHOSTUNREACH),
		failing(syscall.EOPNOTSUPP), failing(syscall.ENETUNREACH), saysTemporary{},
	}
	for _, errno := range passingHere {
		errs = append(errs, failing(errno))
	}
	client, done := serveScripted(t, slog.New(slog.NewTextHandler(&log, nil)), errs...)
	res, err := client.Get("http://unix/x/")
	if err != nil {
		select {
		case served := <-done:
			t.Fatalf("the server ended: %v", served)
		default:
			t.Fatal(err)
		}
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if n := strings.Count(log.String(), "accepting a connection failed"); n != 1 {
		t.Errorf("%d lines of the log for all the failures:\n%s", n, log.String())
	}
}

func TestAnyOtherFailureOfAcceptEndsTheServerOfTheUnixSocket(t *testing.T) {
	_, done := serveScripted(t, slog.New(slog.DiscardHandler), failing(syscall.EINVAL))
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("serveUnix: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server goes on")
	}
}

func TestAListenerWithoutALimitOfPlacesTriesAnAcceptThatFailsForTheMomentAgain(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 3)
	errs <- failing(syscall.ENOBUFS)
	errs <- failing(syscall.ENOMEM)
	errs <- saysTemporary{} // no net/http is below the gate to try this one again
	g := newGate(scripted{below, errs}, -1, -1, slog.New(slog.DiscardHandler)).(*gate)
	t.Cleanup(func() { _ = g.Close() })
	dialGate(t, g)
	c, err := g.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

// Closing the listener ends a pause.
func TestClosingEndsThePauseAfterAFailedAccept(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 100)
	for range cap(errs) {
		errs <- failing(syscall.EMFILE)
	}
	s := newSteady(scripted{below, errs}, slog.New(slog.DiscardHandler))
	done := make(chan error, 1)
	go func() {
		_, err := s.Accept()
		done <- err
	}()
	eventually(t, "the pauses have grown", func() bool { return len(errs) <= cap(errs)-7 })
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Accept goes on")
	}
}
