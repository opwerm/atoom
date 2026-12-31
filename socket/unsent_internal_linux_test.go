package socket

import (
	"log/slog"
	"net"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// plain hides everything of a connection but net.Conn, as a wrapper of a host's listener may.
type plain struct{ net.Conn }

// reaching is such a wrapper that says what it wraps.
type reaching struct{ net.Conn }

func (r reaching) NetConn() net.Conn { return r.Conn }

type wrapping struct {
	net.Listener
	wrap func(net.Conn) net.Conn
}

func (w wrapping) Accept() (net.Conn, error) {
	c, err := w.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return w.wrap(c), nil
}

func TestTheUnsentBytesAreLimitedThroughAWrapperThatSaysWhatItWraps(t *testing.T) {
	for _, c := range []struct {
		name  string
		wrap  func(net.Conn) net.Conn
		lines int
	}{
		{"with NetConn", func(c net.Conn) net.Conn { return reaching{c} }, 0},
		{"two deep", func(c net.Conn) net.Conn { return reaching{reaching{c}} }, 0},
		{"without", func(c net.Conn) net.Conn { return plain{c} }, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			below, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var log safeBuffer
			g := newGate(wrapping{below, c.wrap}, 4, -1, slog.New(slog.NewTextHandler(&log, nil))).(*gate)
			t.Cleanup(func() { _ = g.Close() })
			for range 2 {
				dialGate(t, g)
				got, err := g.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = got.Close() }()
				under := got.(*gated).Conn
				for w, ok := under.(interface{ NetConn() net.Conn }); ok; w, ok = under.(interface{ NetConn() net.Conn }) {
					under = w.NetConn()
				}
				if p, ok := under.(plain); ok {
					under = p.Conn
				}
				raw, err := under.(*net.TCPConn).SyscallConn()
				if err != nil {
					t.Fatal(err)
				}
				var value int
				if cerr := raw.Control(func(fd uintptr) {
					value, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
				}); cerr != nil || err != nil {
					t.Fatal(cerr, err)
				}
				if set := value == unsentLowat; set != (c.lines == 0) {
					t.Errorf("the option is %d", value)
				}
			}
			if n := strings.Count(log.String(), "unsent bytes"); n != c.lines {
				t.Errorf("%d lines of the log, want %d:\n%s", n, c.lines, log.String())
			}
		})
	}
}
