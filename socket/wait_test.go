//go:build unix

package socket_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"atoom.id/socket"
)

// waitPath is a path for a socket, short enough for the kernel, in a directory of this test.
func waitPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "w")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func listenUnix(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// looked runs WaitFor in a bubble and says how long it took by the bubble's clock.
func looked(t *testing.T, path string, limit time.Duration) (time.Duration, error) {
	t.Helper()
	begun := time.Now()
	err := socket.WaitFor(t.Context(), path, limit)
	return time.Since(begun), err
}

func TestWaitForListener(t *testing.T) {
	path := waitPath(t)
	synctest.Test(t, func(t *testing.T) {
		ln := listenUnix(t, path)
		defer func() { _ = ln.Close() }()
		if took, err := looked(t, path, time.Minute); err != nil || took != 0 {
			t.Fatalf("a listener: %v after %s", err, took)
		}
		if _, err := looked(t, path, 0); err != nil {
			t.Fatalf("a listener, one look: %v", err)
		}
	})
}

func TestWaitForNobody(t *testing.T) {
	stale := waitPath(t)
	ln := listenUnix(t, stale)
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	plain := waitPath(t)
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"no file": waitPath(t), "a stale socket": stale, "a plain file": plain} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for _, limit := range []time.Duration{-time.Second, 0, 250 * time.Millisecond, 2 * time.Second} {
					took, err := looked(t, path, limit)
					if !errors.Is(err, socket.ErrNotListening) {
						t.Fatalf("limit %s: %v", limit, err)
					}
					if took != max(limit, 0) {
						t.Fatalf("limit %s: took %s", limit, took)
					}
				}
			})
		})
	}
}

// A path that no wait repairs is an error at once, and not "nothing is listening".
func TestWaitForBadPath(t *testing.T) {
	for name, path := range map[string]string{"empty": "", "too long": "/tmp/" + strings.Repeat("s", 200)} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				took, err := looked(t, path, time.Minute)
				if err == nil || errors.Is(err, socket.ErrNotListening) || took != 0 {
					t.Fatalf("%v after %s", err, took)
				}
			})
		})
	}
}

func TestWaitForLaterListener(t *testing.T) {
	path := waitPath(t)
	synctest.Test(t, func(t *testing.T) {
		made := make(chan *net.UnixListener, 1)
		go func() {
			time.Sleep(350 * time.Millisecond)
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Error(err)
			}
			made <- ln
		}()
		took, err := looked(t, path, time.Minute)
		if ln := <-made; ln != nil {
			defer func() { _ = ln.Close() }()
		}
		if err != nil || took != 400*time.Millisecond {
			t.Fatalf("%v after %s", err, took)
		}
	})
}

func TestWaitForStop(t *testing.T) {
	path := waitPath(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(250 * time.Millisecond)
			cancel()
		}()
		begun := time.Now()
		err := socket.WaitFor(ctx, path, time.Minute)
		if !errors.Is(err, context.Canceled) || errors.Is(err, socket.ErrNotListening) || time.Since(begun) != 250*time.Millisecond {
			t.Fatalf("during the wait: %v after %s", err, time.Since(begun))
		}
		begun = time.Now()
		if err := socket.WaitFor(ctx, path, time.Minute); !errors.Is(err, context.Canceled) || time.Since(begun) != 0 {
			t.Fatalf("an ended context: %v", err)
		}
	})
}

func TestWaitForSendsNothing(t *testing.T) {
	path := waitPath(t)
	ln := listenUnix(t, path)
	defer func() { _ = ln.Close() }()
	if err := socket.WaitFor(t.Context(), path, 0); err != nil {
		t.Fatal(err)
	}
	if err := ln.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// The end of the stream with no byte before it: the connection was closed, and nothing was sent on it.
	if got, err := io.ReadAll(conn); err != nil || len(got) != 0 {
		t.Fatalf("read %q, %v", got, err)
	}
}
