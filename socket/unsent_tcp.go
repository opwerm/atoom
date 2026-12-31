//go:build linux || darwin

package socket

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// unsentLowat is how much of what was written may wait unsent in the system before a writer waits.
const unsentLowat = 64 << 10

// limitUnsent sets TCP_NOTSENT_LOWAT on c, so that a write goes on once a small amount has left, not only once a third of a send
// buffer that may be some MiB is free: the time of an answer counts writes that end. A connection of a host's own listener that
// does not give its socket is asked for the one under it (NetConn). It is false when the option could not be set.
func limitUnsent(c net.Conn) bool {
	for range 8 { // a wrapper of a wrapper, but no circle
		if sc, ok := c.(syscall.Conn); ok {
			raw, err := sc.SyscallConn()
			if err != nil {
				return false
			}
			var set error
			err = raw.Control(func(fd uintptr) {
				set = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, unsentLowat)
			})
			return err == nil && set == nil
		}
		w, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			return false
		}
		c = w.NetConn()
	}
	return false
}
