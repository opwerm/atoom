package nats

// What the driver does while the connection is away: it sends nothing, waits, and tries again under the same id.

import (
	"context"
	"errors"
	"time"

	natsgo "github.com/nats-io/nats.go"
)

const (
	// answerWait bounds an Emit or an Ack whose context has no deadline: the time that JetStream's own client gives a call without one,
	// and long enough for a server that is restarted and the two seconds that nats.go waits between its attempts to reconnect.
	answerWait = 5 * time.Second
	// firstPause and maxPause are the pauses between two tries while the connection is away: doubled from the first to the most.
	firstPause = 50 * time.Millisecond
	maxPause   = 500 * time.Millisecond
)

// errAway is the failure of a try made, or ended, while there was no connection.
var errAway = errors.New("nats: no connection")

// bounded is ctx with a deadline: its own, or [answerWait].
func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, answerWait)
}

// away says whether the connection is down and may come back.
func (s *Service) away() bool {
	nc := s.js.Conn()
	return nc != nil && !nc.IsConnected() && !nc.IsClosed()
}

// connected makes call while there is a connection, and makes it again after a pause when the connection was away, until ctx ends. The
// call is one that may be made twice: a publish under one message id, or an acknowledgement. It returns the error of the last try.
// Every try has ended when connected returns, and nothing of it is left running.
func (s *Service) connected(ctx context.Context, call func(context.Context) error) error {
	for pause := firstPause; ; pause = min(2*pause, maxPause) {
		err := s.try(ctx, call)
		if !errors.Is(err, errAway) && !errors.Is(err, natsgo.ErrReconnectBufExceeded) && !errors.Is(err, natsgo.ErrDisconnected) {
			return err
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// try makes call once, if there is a connection. A request that is under way when the connection is lost would get no answer, so the try
// ends there, and is [errAway].
func (s *Service) try(ctx context.Context, call func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	nc := s.js.Conn()
	if nc == nil {
		return call(ctx)
	}
	// Listen first, then look: a connection lost between the two is then seen.
	lost := nc.StatusChanged(natsgo.RECONNECTING, natsgo.DISCONNECTED, natsgo.CLOSED)
	defer nc.RemoveStatusListener(lost)
	switch {
	case nc.IsClosed():
		return natsgo.ErrConnectionClosed
	case !nc.IsConnected():
		// Nothing is handed to nats.go, which may keep what it is given and send it after the reconnect.
		return errAway
	}
	tctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-lost:
			cancel(errAway)
		case <-tctx.Done():
		}
	}()
	err := call(tctx)
	cancel(nil)
	<-done
	if err != nil && ctx.Err() == nil && errors.Is(context.Cause(tctx), errAway) {
		return errAway
	}
	return err
}

// warnOfBuffer says once that the host's connection keeps publishes while it is away, which the driver cannot undo: a publish that
// nats.go took as the connection was lost is sent after the reconnect.
func (s *Service) warnOfBuffer() {
	s.bufferWarned.Do(func() {
		if nc := s.js.Conn(); nc != nil && nc.Opts.ReconnectBufSize >= 0 {
			s.log().Warn("NATS: the connection keeps publishes while it is away, so an emit that was not answered may be sent later: "+
				"connect with ReconnectBufSize(-1)", "call", "Publish")
		}
	})
}

// failed logs the first emit that fails, and works the first that succeeds after it: not one line for each call.
func (s *Service) failed(what string, err error) {
	if s.failing.CompareAndSwap(false, true) {
		s.log().Error("NATS failed", "call", what, "err", err)
	}
}

func (s *Service) works() {
	if s.failing.CompareAndSwap(true, false) {
		s.log().Info("NATS works again", "call", "Publish")
	}
}
