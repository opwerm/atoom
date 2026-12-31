package socket

import (
	"errors"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"
)

const (
	// acceptRetryFirst and acceptRetryMost bound the pause after an accept that failed for the moment.
	acceptRetryFirst = 5 * time.Millisecond
	acceptRetryMost  = time.Second
)

// passing are the errors of accept(2) after which it may succeed a moment later, named so that the listeners of both languages go
// on after the same ones. passingHere adds those that only one system has.
var passing = append([]syscall.Errno{
	syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM,
	syscall.ECONNABORTED, syscall.ECONNRESET, syscall.EPROTO,
	syscall.ENETDOWN, syscall.ENOPROTOOPT, syscall.EHOSTDOWN, syscall.EHOSTUNREACH, syscall.EOPNOTSUPP, syscall.ENETUNREACH,
}, passingHere...)

// temporary says whether an accept that failed with err may succeed a moment later: err is one of passing, or it says so itself,
// which net/http asks too, so that an error of a host's own listener can.
func temporary(err error) bool {
	for _, errno := range passing {
		if errors.Is(err, errno) {
			return true
		}
	}
	ne, ok := err.(net.Error)   //nolint:errorlint // net/http asks exactly this
	return ok && ne.Temporary() //nolint:staticcheck // and this
}

// steady is a listener whose Accept goes on after a failure that is temporary. The network listener and the UNIX socket accept
// through one; the listener of the metrics has what net/http does, and the one in process has no such failures.
type steady struct {
	net.Listener
	log     *slog.Logger
	closing chan struct{} // closed with the listener
	once    sync.Once

	mu     sync.Mutex
	logged time.Time
}

func newSteady(ln net.Listener, log *slog.Logger) *steady {
	return &steady{Listener: ln, log: log, closing: make(chan struct{})}
}

// Accept tries again after a temporary failure, after a short pause. Any other error is returned as it is, and ends the server.
func (s *steady) Accept() (net.Conn, error) {
	var pause time.Duration
	for {
		c, err := s.Listener.Accept()
		if err == nil {
			return c, nil
		}
		if !temporary(err) {
			return nil, err
		}
		s.report(err)
		pause = min(max(2*pause, acceptRetryFirst), acceptRetryMost)
		select {
		case <-time.After(pause):
		case <-s.closing:
			return nil, &net.OpError{Op: "accept", Net: s.Addr().Network(), Addr: s.Addr(), Err: net.ErrClosed}
		}
	}
}

// report writes a line of the log about a failure, at most one in each gateLogEvery.
func (s *steady) report(err error) {
	s.mu.Lock()
	due := time.Since(s.logged) >= gateLogEvery
	if due {
		s.logged = time.Now()
	}
	s.mu.Unlock()
	if due {
		s.log.Warn("accepting a connection failed; trying again", "error", err)
	}
}

// Close ends a pause of Accept and closes the listener below.
func (s *steady) Close() error {
	s.once.Do(func() { close(s.closing) })
	return s.Listener.Close()
}
