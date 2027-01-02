package socket_test

import (
	"context"
	"errors"
	"flag"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
)

// A server removes the socket file that it made, and no other.

// serveEmpty serves b until the returned stop is called; the handler answers at once, or waits for hold.
func serveEmpty(t *testing.T, b *socket.Bound, started chan<- struct{}, hold <-chan struct{}) (stop func(), served <-chan error) {
	t.Helper()
	h := connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
		if hold != nil {
			close(started)
			<-hold
		}
		return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, procedure, h) }()
	return cancel, done
}

func callSocket(path string) error {
	hc := socket.Client(path)
	defer hc.CloseIdleConnections()
	c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](hc, "http://unix"+procedure)
	_, err := c.CallUnary(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{}))
	return err
}

func TestAServerThatEndsItsStopLeavesTheSocketOfTheServerThatTookThePath(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	old, err := socket.Listen(socket.Config{Socket: path, ShutdownGrace: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	started, hold := make(chan struct{}), make(chan struct{})
	defer close(hold)
	stopOld, oldServed := serveEmpty(t, old, started, hold)
	go func() { _ = callSocket(path) }()
	<-started
	stopOld()

	// The old server is in its stop time: once its listener is closed, the path is free to take.
	var next *socket.Bound
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if next, err = socket.Listen(socket.Config{Socket: path}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	stopNext, nextServed := serveEmpty(t, next, nil, nil)
	defer func() {
		stopNext()
		if err := <-nextServed; err != nil {
			t.Error(err)
		}
	}()
	select {
	case err := <-oldServed:
		t.Fatalf("the old server ended before the new one had the path: the test shows nothing (%v)", err)
	default:
	}
	if err := <-oldServed; err != nil {
		t.Fatal(err)
	}
	if err := callSocket(path); err != nil {
		t.Fatalf("a call to the new server: %v", err)
	}
}

// With no connection left, nothing holds the inode of a closed listener's file, and a file system may give its number to the next
// socket (ext4 does): the file of the next server is then told apart by its time alone.
func TestTheSocketOfALaterServerIsNotRemovedWhenItHasTheNumberOfTheOldOne(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	b, err := socket.Listen(socket.Config{Socket: path})
	if err != nil {
		t.Fatal(err)
	}
	was, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The same file with another time stands for a later file with the same number, on every file system.
	later := was.ModTime().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("a file that is not the one made was removed: %v", err)
	}
}

func TestTheNormalEndRemovesTheSocketFile(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	gone := func(what string) {
		t.Helper()
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: the socket file is still there: %v", what, err)
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o660} {
		b, err := socket.Listen(socket.Config{Socket: path, Mode: mode, GID: uint32(os.Getegid())}) //nolint:gosec // a gid is non-negative
		if err != nil {
			t.Fatal(err)
		}
		stop, served := serveEmpty(t, b, nil, nil)
		if err := callSocket(path); err != nil {
			t.Fatal(err)
		}
		stop()
		if err := <-served; err != nil {
			t.Fatal(err)
		}
		gone("after Serve")
	}
	b, err := socket.Listen(socket.Config{Socket: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	gone("after Close")
	// No file at the end is nothing to remove, and no error.
	stop, served := func() (func(), <-chan error) {
		b, err := socket.Listen(socket.Config{Socket: path})
		if err != nil {
			t.Fatal(err)
		}
		return serveEmpty(t, b, nil, nil)
	}()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("another's"), 0o600); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "another's" { //nolint:gosec // the test's own file
		t.Fatalf("another file at the path was touched: %q %v", b, err)
	}
}

func TestTheMetricsLeaveTheSocketOfTheOneThatTookThePath(t *testing.T) {
	path := filepath.Join(shortDir(t), "m")
	serve := func() func() {
		t.Helper()
		var m socket.Metrics
		flags := flag.NewFlagSet("t", flag.ContinueOnError)
		m.Register(flags)
		if err := flags.Parse([]string{"--metrics", "unix:" + path}); err != nil {
			t.Fatal(err)
		}
		stop, err := m.Serve(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		if err != nil {
			t.Fatal(err)
		}
		return stop
	}
	stopOld := serve()
	// The file is taken away under the running listener, and another listens at the path.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	defer serve()()
	stopOld()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the file of the new listener: %v", err)
	}
}
