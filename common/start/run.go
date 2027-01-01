package start

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync/atomic"
	"time"
)

// serveAfterStop is how long Run still waits, once every Stop has returned, for the Serve of a unit whose Stop failed.
const serveAfterStop = time.Second

// ErrStopUnfinished is in the error of [Run] when a Stop did not finish within its grace and nothing else failed. A program that is
// restarted with one slow request still open has not failed: it may log this and end with exit code 0.
var ErrStopUnfinished = errors.New("a stop did not finish within its grace")

var (
	// errEnded is the failure of a Serve that returned with no stop: a listener that is gone.
	errEnded = errors.New("ended with no stop")
	// errIncomplete refuses a unit that Run could not serve or could not end.
	errIncomplete = errors.New("a unit needs a Serve and a Stop")
)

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
	expired  bool // a Stop that returned at or after the deadline of its context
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
// ended with no stop, or an error of a Stop. Each later failure is logged to slog.Default() with the name of its unit.
//
// A Stop that did not finish is not a failure: one that returned when its grace was over, with an error that is
// context.DeadlineExceeded (or the os.ErrDeadlineExceeded of a connection) and nothing else. When there is no failure, the result
// wraps it and errors.Is finds [ErrStopUnfinished]; a failure never answers to that. An error that is joined of the deadline and
// something else is a failure, and so is http.ErrServerClosed joined with something else. A unit that is itself a Run, and returns
// its ErrStopUnfinished after a stop, counts as a stop that did not finish, also when a time limit of a store is joined to it.
//
// A unit with no Serve or no Stop is an error at once, before anything is served. With no unit, Run waits for the end of ctx.
func Run(ctx context.Context, grace time.Duration, units ...Unit) error {
	if len(units) == 0 {
		<-ctx.Done()
		return nil
	}
	for _, u := range units {
		if u.Serve == nil || u.Stop == nil {
			return fmt.Errorf("%s: %w", u.Name, errIncomplete)
		}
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
				err := u.Stop(within)
				// The clock, not within.Err: a network call ends by the same deadline, often before the context has noted it.
				deadline, _ := within.Deadline()
				outcomes <- outcome{unit: i, stop: true, err: err, expired: !time.Now().Before(deadline)}
			}()
		}
	}

	var (
		found         verdict
		served        = make([]bool, len(units)) // its Serve returned, or is waited for no longer
		stopFailed    = make([]bool, len(units))
		serves, stops = len(units), len(units) // still awaited
		giveUp        <-chan time.Time
		done          = ctx.Done()
	)
	begin := func() {
		if !stopping.Load() {
			done = nil
			stopAll()
		}
	}
	take := func(o outcome) {
		found.note(units[o.unit].Name, o)
		if o.stop {
			stops--
			stopFailed[o.unit] = o.err != nil
			if stops == 0 {
				giveUp = time.After(serveAfterStop)
			}
			return
		}
		if !served[o.unit] {
			served[o.unit] = true
			serves--
		}
		begin()
	}
	for serves > 0 || stops > 0 {
		select {
		case <-done:
			begin()
		case o := <-outcomes:
			take(o)
		case <-giveUp:
			// What has arrived meanwhile is taken first, so that no failure is dropped.
			for waiting := true; waiting; {
				select {
				case o := <-outcomes:
					take(o)
				default:
					waiting = false
				}
			}
			for i := range units {
				if stopFailed[i] && !served[i] {
					served[i] = true
					serves--
				}
			}
		}
	}
	if found.failure != nil {
		return found.failure
	}
	return found.unfinished
}

// verdict is what Run has learnt from the outcomes so far.
type verdict struct{ failure, unfinished error }

// note sorts one outcome of the unit of that name.
func (v *verdict) note(name string, o outcome) {
	// The result of a Run inside the unit that says only that a stop of its own did not finish.
	nested := errors.Is(o.err, ErrStopUnfinished) &&
		onlyOf(o.err, ErrStopUnfinished, context.DeadlineExceeded, os.ErrDeadlineExceeded)
	switch {
	case nested && !o.byItself:
		v.notFinished(fmt.Errorf("%s: %w", name, o.err))
	case o.stop && o.err == nil:
	// A connection that ends by the deadline can say os.ErrDeadlineExceeded, which is not the context's (golang/go#64449).
	case o.stop && o.expired && onlyOf(o.err, context.DeadlineExceeded, os.ErrDeadlineExceeded):
		v.notFinished(fmt.Errorf("%s: %w: %w", name, ErrStopUnfinished, o.err))
	case o.stop:
		v.fail(name, fmt.Errorf("%s: stop: %w", name, o.err))
	case o.err != nil && !onlyOf(o.err, http.ErrServerClosed):
		v.fail(name, fmt.Errorf("%s: %w", name, o.err))
	case o.byItself && o.err != nil:
		v.fail(name, fmt.Errorf("%s: %w: %w", name, errEnded, o.err))
	case o.byItself:
		v.fail(name, fmt.Errorf("%s: %w", name, errEnded))
	}
}

func (v *verdict) notFinished(err error) {
	if v.unfinished == nil {
		v.unfinished = err
	}
}

// fail keeps the first failure and logs each later one.
func (v *verdict) fail(name string, err error) {
	if errors.Is(err, ErrStopUnfinished) {
		err = masked{err} // a Run inside the unit put it there beside a failure
	}
	if v.failure == nil {
		v.failure = err
		return
	}
	logger(nil).Error("another failure", "unit", name, "error", err.Error())
}

// masked is a failure that holds the whole error of a unit and does not answer to ErrStopUnfinished. It has no Unwrap.
type masked struct{ err error }

func (e masked) Error() string { return e.err.Error() }

func (e masked) Is(target error) bool {
	return target != ErrStopUnfinished && errors.Is(e.err, target)
}

func (e masked) As(target any) bool { return errors.As(e.err, target) }

// onlyOf says whether err is made of the targets alone: errors.Is would also find one that is joined with something else.
func onlyOf(err error, targets ...error) bool {
	switch e := err.(type) { //nolint:errorlint // the tree itself is walked here
	case masked: // the failure of a Run inside: all that it holds counts
		return onlyOf(e.err, targets...)
	case interface{ Unwrap() []error }:
		if all := e.Unwrap(); len(all) > 0 {
			return !slices.ContainsFunc(all, func(inner error) bool { return !onlyOf(inner, targets...) })
		}
	case interface{ Unwrap() error }:
		if inner := e.Unwrap(); inner != nil {
			return onlyOf(inner, targets...)
		}
	}
	return slices.ContainsFunc(targets, func(target error) bool { return errors.Is(err, target) })
}
