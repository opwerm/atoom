package start

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// serveAfterStop is how long Run still waits, once every Stop has returned, for the Serve of a unit whose Stop failed.
const serveAfterStop = time.Second

// ErrStopUnfinished is in the error of [Run] when a Stop did not finish within its grace and nothing else failed. A program that is
// restarted with one slow request still open has not failed: it may log this and end with exit code 0.
var ErrStopUnfinished = errors.New("a stop did not finish within its grace")

// errEnded is the failure of a Serve that returned nil with no stop: a listener that is gone.
var errEnded = errors.New("ended with no stop")

// Unit is one thing that a program serves, with the way to end it.
type Unit struct {
	Name string
	// Serve blocks until the unit has ended. After its Stop it returns nil or http.ErrServerClosed; any other error is a failure.
	Serve func() error
	// Stop ends Serve. It returns context.DeadlineExceeded when its context ended first. It may be called before Serve has begun,
	// and Serve then returns at once.
	Stop func(context.Context) error
}

// HTTP is the unit of one listener with its server. The listener is bound by the caller; for TLS it is one of tls.NewListener.
//
// Stop is the server's Shutdown and nothing else: no connection is closed by force. A handler that still runs when the grace is over
// goes on, and ends with the process. A connection that was taken over (http.Hijacker), as of a WebSocket, is the program's to end.
func HTTP(name string, ln net.Listener, s *http.Server) Unit {
	return Unit{Name: name, Serve: func() error { return s.Serve(ln) }, Stop: s.Shutdown}
}

// outcome is what a Serve or a Stop of one unit returned.
type outcome struct {
	unit     int
	stop     bool // of Stop, else of Serve
	err      error
	byItself bool // a Serve that returned before any stop
}

// Run serves all units, whose listeners the caller has bound. When ctx ends, or one Serve returns, it calls every Stop at the same
// time, each with a context of its own that ends after grace (and has ended already for a grace of 0 or less), and it returns once
// every Stop and every Serve has returned. Run itself cuts nothing off: what happens at the end of the grace is each Stop's own.
//
// One exception keeps Run from waiting for ever: a Serve whose Stop returned an error, and so may never return, is waited for one
// second after the last Stop returned. Then Run returns and leaves it running, to end with the process.
//
// The result is nil after a clean stop. Else it is the first failure, with the name of its unit: an error of a Serve, a Serve that
// ended with no stop, or an error of a Stop. A Stop that returned context.DeadlineExceeded is not such a failure: when there is no
// other, the result wraps it and errors.Is finds [ErrStopUnfinished].
//
// With no unit, Run waits for the end of ctx.
func Run(ctx context.Context, grace time.Duration, units ...Unit) error {
	if len(units) == 0 {
		<-ctx.Done()
		return nil
	}
	var stopping atomic.Bool
	// Room for every result: a Serve that Run leaves behind is never blocked.
	outcomes := make(chan outcome, 2*len(units))
	for i, u := range units {
		go func() {
			err := u.Serve()
			outcomes <- outcome{unit: i, err: err, byItself: !stopping.Load() && ctx.Err() == nil}
		}()
	}
	stopAll := func() {
		stopping.Store(true)
		for i, u := range units {
			go func() {
				within, cancel := context.WithTimeout(context.Background(), grace) // ctx has ended: not from it
				defer cancel()
				outcomes <- outcome{unit: i, stop: true, err: u.Stop(within)}
			}()
		}
	}

	var (
		failure, unfinished error
		served              = make([]bool, len(units)) // its Serve returned, or is waited for no longer
		stopFailed          = make([]bool, len(units))
		serves, stops       = len(units), len(units) // still awaited
		giveUp              <-chan time.Time
		done                = ctx.Done()
	)
	begin := func() {
		if !stopping.Load() {
			done = nil
			stopAll()
		}
	}
	fail := func(err error) {
		if failure == nil {
			failure = err
		}
	}
	for serves > 0 || stops > 0 {
		select {
		case <-done:
			begin()
		case o := <-outcomes:
			name := units[o.unit].Name
			if o.stop {
				stops--
				if o.err != nil {
					stopFailed[o.unit] = true
					switch {
					case !errors.Is(o.err, context.DeadlineExceeded):
						fail(fmt.Errorf("%s: stop: %w", name, o.err))
					case unfinished == nil:
						unfinished = fmt.Errorf("%s: %w: %w", name, ErrStopUnfinished, o.err)
					}
				}
				if stops == 0 {
					giveUp = time.After(serveAfterStop)
				}
				continue
			}
			switch {
			case o.err != nil && !errors.Is(o.err, http.ErrServerClosed):
				fail(fmt.Errorf("%s: %w", name, o.err))
			case o.byItself && o.err != nil:
				fail(fmt.Errorf("%s: %w: %w", name, errEnded, o.err))
			case o.byItself:
				fail(fmt.Errorf("%s: %w", name, errEnded))
			}
			if !served[o.unit] {
				served[o.unit] = true
				serves--
			}
			begin()
		case <-giveUp:
			for i := range units {
				if stopFailed[i] && !served[i] {
					served[i] = true
					serves--
				}
			}
		}
	}
	if failure != nil {
		return failure
	}
	return unfinished
}
