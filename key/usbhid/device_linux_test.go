//go:build linux && !android && (amd64 || arm64)

package usbhid

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"atoom.id/key/usbhid/internal/wire"
)

// The frame code runs here over one end of a SOCK_SEQPACKET pair, which keeps the bounds of each message as a hidraw node keeps
// those of a report. No device is opened.

func pair(t *testing.T) (*link, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	l, err := newLink(fds[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = l.Close()
		_ = unix.Close(fds[1])
	})
	return l, fds[1]
}

func TestFramesBothWays(t *testing.T) {
	l, peer := pair(t)
	var f [wire.FrameSize]byte
	for i := range f {
		f[i] = byte(i + 1)
	}
	if err := l.WriteFrame(&f, time.Second); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 128)
	n, err := unix.Read(peer, got)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1+wire.FrameSize || got[0] != 0 || !bytes.Equal(got[1:n], f[:]) {
		t.Fatalf("the device got %d bytes: a report number of zero and the frame are expected", n)
	}
	for _, size := range []int{wire.FrameSize, 3, wire.FrameSize + 1} {
		if _, err := unix.Write(peer, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		n, err := l.ReadFrame(make([]byte, wire.FrameSize+1), time.Second)
		if err != nil || n != size {
			t.Errorf("a report of %d bytes: %d, %v", size, n, err)
		}
	}
}

func TestReadTimesOutAndWakes(t *testing.T) {
	l, peer := pair(t)
	buf := make([]byte, wire.FrameSize+1)
	if _, err := l.ReadFrame(buf, time.Millisecond); !errors.Is(err, wire.ErrTimeout) {
		t.Errorf("quiet: %v", err)
	}
	l.Wake()
	l.Wake()
	if _, err := l.ReadFrame(buf, time.Minute); !errors.Is(err, wire.ErrWoken) {
		t.Errorf("woken before the call: %v", err)
	}
	if _, err := l.ReadFrame(buf, time.Millisecond); !errors.Is(err, wire.ErrTimeout) {
		t.Errorf("a wake is taken once: %v", err)
	}
	done := make(chan error)
	go func() {
		_, err := l.ReadFrame(buf, time.Minute)
		done <- err
	}()
	l.Wake()
	if err := <-done; !errors.Is(err, wire.ErrWoken) {
		t.Errorf("woken in the call: %v", err)
	}
	// A report that waits comes before a wake.
	if _, err := unix.Write(peer, make([]byte, wire.FrameSize)); err != nil {
		t.Fatal(err)
	}
	l.Wake()
	if n, err := l.ReadFrame(buf, time.Second); err != nil || n != wire.FrameSize {
		t.Errorf("report and wake: %d, %v", n, err)
	}
}

func TestGoneAndClosed(t *testing.T) {
	l, peer := pair(t)
	if err := unix.Close(peer); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ReadFrame(make([]byte, wire.FrameSize+1), time.Second); !errors.Is(err, ErrGone) {
		t.Errorf("read: %v", err)
	}
	var f [wire.FrameSize]byte
	if err := l.WriteFrame(&f, time.Second); !errors.Is(err, ErrGone) {
		t.Errorf("write: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal("second close:", err)
	}
	l.Wake() // after Close it does nothing
	if _, err := l.ReadFrame(make([]byte, wire.FrameSize+1), time.Second); !errors.Is(err, ErrClosed) {
		t.Errorf("read after close: %v", err)
	}
	if err := l.WriteFrame(&f, time.Second); !errors.Is(err, ErrClosed) {
		t.Errorf("write after close: %v", err)
	}
}
