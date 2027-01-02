//go:build linux && !android && (amd64 || arm64)

package usbhid

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"atoom.id/key/usbhid/internal/wire"
)

// maxWait is the longest one call waits.
const maxWait = time.Minute

func openCandidate(c Candidate) (*Device, error) {
	return openChecked(c, func(st *unix.Stat_t) error {
		if st.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(st.Rdev) != c.Major || unix.Minor(st.Rdev) != c.Minor {
			return fmt.Errorf("%w: %s", ErrNotHIDNode, c.NodePath)
		}
		return nil
	})
}

// openChecked opens the node of c. It first opens the path with O_PATH, which opens nothing, without following a link, and runs
// check on it; only then does it open the same inode through /proc/self/fd and check again. After the open it reads sysfs again.
// check is a parameter only so that this package's tests run the rest without a character device.
func openChecked(c Candidate, check func(*unix.Stat_t) error) (*Device, error) {
	if c.sysDir == "" {
		return nil, fmt.Errorf("%w: the candidate did not come from Discover", ErrWrongDevice)
	}
	pfd, err := unix.Open(c.NodePath, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: c.NodePath, Err: err}
	}
	defer func() { _ = unix.Close(pfd) }()
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		return nil, &os.PathError{Op: "fstat", Path: c.NodePath, Err: err}
	}
	if err := check(&st); err != nil {
		return nil, err
	}
	// Blocking on purpose: see the package comment.
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(pfd), unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			// The node was there a moment ago: this is not a missing node.
			return nil, fmt.Errorf("usbhid: %s cannot be reopened through /proc/self/fd", c.NodePath)
		}
		return nil, &os.PathError{Op: "open", Path: c.NodePath, Err: err}
	}
	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil || st2.Dev != st.Dev || st2.Ino != st.Ino || st2.Rdev != st.Rdev || check(&st2) != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%w: %s changed while it was opened", ErrNotHIDNode, c.NodePath)
	}
	// The numbers of a node are used again after an unplug: sysfs must still describe the same device.
	if now, ok := describe(c.sysDir, c.PortPath, c.devDir); !ok || now != c {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%w: sysfs of port %s changed", ErrWrongDevice, c.PortPath)
	}
	// The lock that libfido2 takes on the node, without waiting. It ends when fd is closed.
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s is locked", ErrBusyElsewhere, c.NodePath)
		}
		return nil, &os.PathError{Op: "flock", Path: c.NodePath, Err: err}
	}
	l, err := newLink(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &Device{link: l, vendor: c.VendorID}, nil
}

// link is the wire.Link over one descriptor.
type link struct {
	mu     sync.Mutex // the calls on fd
	fd     int
	closed bool

	wmu  sync.Mutex // the wake descriptor, which Wake uses while a call holds mu
	wake int        // -1 after Close
}

func newLink(fd int) (*link, error) {
	w, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("usbhid: eventfd: %w", err)
	}
	return &link{fd: fd, wake: w}, nil
}

// Wake implements wire.Link.
func (l *link) Wake() {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	if l.wake >= 0 {
		// An eventfd write fails only when its count would overflow, and then the wait is woken already.
		_, _ = unix.Write(l.wake, []byte{1, 0, 0, 0, 0, 0, 0, 0})
	}
}

// Close implements wire.Link.
func (l *link) Close() error {
	l.Wake()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	l.wmu.Lock()
	_ = unix.Close(l.wake)
	l.wake = -1
	l.wmu.Unlock()
	return unix.Close(l.fd)
}

// poll waits until one of fds has an event or the deadline passes. It starts again after a signal, with the time that is left.
func poll(fds []unix.PollFd, deadline time.Time) error {
	for {
		ms := max((time.Until(deadline)+time.Millisecond-1)/time.Millisecond, 0)
		n, err := unix.Poll(fds, int(ms))
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return fmt.Errorf("usbhid: poll: %w", err)
		case n == 0:
			return wire.ErrTimeout
		}
		return nil
	}
}

// gone makes the error of a failed read or write.
func gone(what string, err error) error {
	for _, e := range []unix.Errno{unix.ENODEV, unix.EIO, unix.ESHUTDOWN, unix.ENXIO, unix.ECONNRESET} {
		if errors.Is(err, e) {
			return fmt.Errorf("usbhid: %s: %w: %w", what, ErrGone, err)
		}
	}
	// A failed transfer: the device may still be plugged in, and may still blink.
	for _, e := range []unix.Errno{unix.EPROTO, unix.EILSEQ, unix.EPIPE} {
		if errors.Is(err, e) {
			return fmt.Errorf("usbhid: %s: %w, if the key is still plugged in unplug it and do not touch it: %w", what, ErrGone, err)
		}
	}
	return fmt.Errorf("usbhid: %s: %w", what, err)
}

// ReadFrame implements wire.Link. A report that waits is read before a wake is taken.
func (l *link) ReadFrame(p []byte, timeout time.Duration) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, ErrClosed
	}
	// mu is held, so Close cannot take the wake descriptor away during the call.
	l.wmu.Lock()
	wake := l.wake
	l.wmu.Unlock()
	fds := []unix.PollFd{
		{Fd: int32(l.fd), Events: unix.POLLIN}, //nolint:gosec // a descriptor fits
		{Fd: int32(wake), Events: unix.POLLIN}, //nolint:gosec // a descriptor fits
	}
	if err := poll(fds, time.Now().Add(min(timeout, maxWait))); err != nil {
		return 0, err
	}
	switch r := fds[0].Revents; {
	case r&unix.POLLIN != 0:
		for {
			n, err := unix.Read(l.fd, p)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return 0, gone("read", err)
			}
			if n == 0 {
				return 0, fmt.Errorf("usbhid: read: %w: end of file", ErrGone)
			}
			return n, nil
		}
	case r&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0:
		return 0, fmt.Errorf("usbhid: poll: %w", ErrGone)
	}
	var b [8]byte
	_, _ = unix.Read(wake, b[:]) // take the wake
	return 0, wire.ErrWoken
}

// WriteFrame implements wire.Link. The first byte of a hidraw write is the report number, zero for a device without numbers.
// timeout is only the wait for the node to be writable, which a hidraw node always is: the write can block until the kernel's
// USB timeout, about 5 seconds.
func (l *link) WriteFrame(f *[wire.FrameSize]byte, timeout time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	fds := []unix.PollFd{{Fd: int32(l.fd), Events: unix.POLLOUT}} //nolint:gosec // a descriptor fits
	if err := poll(fds, time.Now().Add(min(timeout, maxWait))); err != nil {
		return err
	}
	if fds[0].Revents&unix.POLLOUT == 0 {
		return fmt.Errorf("usbhid: poll: %w", ErrGone)
	}
	var out [1 + wire.FrameSize]byte
	copy(out[1:], f[:])
	for {
		n, err := unix.Write(l.fd, out[:])
		if errors.Is(err, unix.EINTR) {
			continue // nothing was written
		}
		if err != nil {
			return gone("write", err)
		}
		if n != len(out) {
			return fmt.Errorf("usbhid: write: %d bytes of %d", n, len(out))
		}
		return nil
	}
}
