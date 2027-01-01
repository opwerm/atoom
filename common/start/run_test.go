package start_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/start"
)

// fake is a unit in a bubble: it serves until it is stopped or told to end, and its Stop takes a time of its own.
type fake struct {
	name   string
	fails  error         // Serve returns it after failsAt, with no stop
	at     time.Duration // 0: Serve does not end by itself
	served error         // what Serve returns after its stop
	drain  time.Duration // what Stop takes; longer than the grace is a Stop that gives up
	stop   error         // what Stop returns once it drained
	late   time.Duration // how long Serve goes on after Stop returned
	stays  bool          // Serve never returns after a stop
	joins  error         // a Stop that gives up joins this to the error of its context
}

func (f fake) unit(t *testing.T, grace time.Duration, forever <-chan struct{}) start.Unit {
	stopped := make(chan struct{})
	return start.Unit{
		Name: f.name,
		Serve: func() error {
			var fail <-chan time.Time
			if f.at > 0 {
				fail = time.After(f.at)
			}
			select {
			case <-fail:
				return f.fails
			case <-stopped:
			}
			if f.stays {
				<-forever
			}
			time.Sleep(f.late)
			return f.served
		},
		Stop: func(ctx context.Context) error {
			defer close(stopped)
			deadline, has := ctx.Deadline()
			if !has || time.Until(deadline) != grace || ctx.Err() != nil {
				t.Errorf("%s: the context of Stop: %v, %s left, %v", f.name, has, time.Until(deadline), ctx.Err())
			}
			select {
			case <-time.After(f.drain):
				return f.stop
			case <-ctx.Done():
				return errors.Join(ctx.Err(), f.joins)
			}
		},
	}
}

func TestRun(t *testing.T) {
	const s = time.Second
	const grace = 10 * s
	broken := errors.New("broken")
	nested := unfinishedRun(t)
	for name, c := range map[string]struct {
		units      []fake
		cancel     time.Duration // 0: ctx does not end
		took       time.Duration
		is         []error // all found in the result; none: nil
		unfinished bool
		text       string
	}{
		"a clean stop": {
			units: []fake{{name: "a", served: http.ErrServerClosed}, {name: "b"}}, cancel: s, took: s,
		},
		"stops at the same time": {
			units: []fake{{name: "a", drain: 3 * s}, {name: "b", drain: 3 * s}}, cancel: s, took: 4 * s,
		},
		"Serve returns after its Stop": {
			units: []fake{{name: "a", late: 5 * s}}, cancel: s, took: 6 * s,
		},
		"one fails": {
			units: []fake{{name: "a", drain: s}, {name: "b", at: 2 * s, fails: broken}}, took: 3 * s,
			is: []error{broken}, text: "b: broken",
		},
		"one ends by itself": {
			units: []fake{{name: "a"}, {name: "b", at: s}}, took: s, text: "b: ended with no stop",
		},
		"one is closed by another hand": {
			units: []fake{{name: "b", at: s, fails: http.ErrServerClosed}}, took: s,
			is: []error{http.ErrServerClosed}, text: "b: ended with no stop",
		},
		"Serve fails while it is stopped": {
			units: []fake{{name: "a", served: broken}}, cancel: s, took: s, is: []error{broken}, text: "a: broken",
		},
		"a Stop fails": {
			units: []fake{{name: "a", stop: broken}}, cancel: s, took: s, is: []error{broken}, text: "a: stop: broken",
		},
		"a Stop is not finished": {
			units: []fake{{name: "slow", drain: time.Hour}, {name: "b"}}, cancel: s, took: 11 * s,
			is: []error{start.ErrStopUnfinished, context.DeadlineExceeded}, unfinished: true, text: "slow: ",
		},
		"unfinished, then a failure": {
			units: []fake{{name: "slow", drain: time.Hour}, {name: "b", late: 12 * s, served: broken}}, cancel: s, took: 13 * s,
			is: []error{broken}, text: "b: broken",
		},
		"a failure, then unfinished": {
			units: []fake{{name: "slow", drain: time.Hour}, {name: "b", at: s, fails: broken}}, took: 11 * s,
			is: []error{broken}, text: "b: broken",
		},
		"unfinished, then a Stop that fails": {
			units: []fake{{name: "slow", drain: time.Hour}, {name: "b", drain: grace - 1, stop: broken}}, cancel: s, took: 11 * s,
			is: []error{broken}, text: "b: stop: broken",
		},
		"a Stop joins its deadline with a failure": {
			units: []fake{{name: "a", drain: time.Hour, joins: broken}}, cancel: s, took: 11 * s,
			is: []error{broken, context.DeadlineExceeded}, text: "a: stop: ",
		},
		"Serve joins ErrServerClosed with a failure": {
			units: []fake{{name: "a", served: errors.Join(http.ErrServerClosed, broken)}}, cancel: s, took: s,
			is: []error{broken}, text: "a: ",
		},
		"a Stop has a time limit of its own": {
			units: []fake{{name: "a", drain: s, stop: context.DeadlineExceeded}}, cancel: s, took: 2 * s,
			is: []error{context.DeadlineExceeded}, text: "a: stop: ",
		},
		"a Run inside did not finish": {
			units: []fake{{name: "a", served: nested}, {name: "b"}}, cancel: s, took: s,
			is: []error{start.ErrStopUnfinished}, unfinished: true, text: "a: ",
		},
		"a Run inside did not finish, as its Stop says": {
			units: []fake{{name: "a", stop: nested}}, cancel: s, took: s,
			is: []error{start.ErrStopUnfinished}, unfinished: true, text: "a: ",
		},
		"a Run inside did not finish reading a connection": {
			units: []fake{{name: "a", served: unfinishedRunWith(t, os.ErrDeadlineExceeded)}}, cancel: s, took: s,
			is: []error{start.ErrStopUnfinished, os.ErrDeadlineExceeded}, unfinished: true, text: "a: ",
		},
		"a Run inside did not finish, then a failure": {
			units: []fake{{name: "a", served: nested}, {name: "b", late: s, served: broken}}, cancel: s, took: 2 * s,
			is: []error{broken}, text: "b: broken",
		},
		"a Run inside ends with no stop": {
			units: []fake{{name: "a", at: s, fails: nested}}, took: s,
			is: []error{context.DeadlineExceeded}, text: "a: ",
		},
		"a Run inside joins a failure": {
			units: []fake{{name: "a", served: errors.Join(nested, broken)}}, cancel: s, took: s,
			is: []error{broken}, text: "a: ",
		},
		"the failure of a Run inside, then joined to a deadline": {
			units: []fake{{name: "a", drain: time.Hour, joins: failedRun(t, errors.Join(nested, broken))}}, cancel: s, took: 11 * s,
			is: []error{broken, context.DeadlineExceeded}, text: "a: stop: ",
		},
		"a Serve that never returns after its Stop gave up": {
			units: []fake{{name: "a", drain: time.Hour, stays: true}}, cancel: s, took: 12 * s,
			is: []error{start.ErrStopUnfinished}, unfinished: true,
		},
		"a Serve that never returns after its Stop failed": {
			units: []fake{{name: "a", stop: broken, stays: true}}, cancel: s, took: 2 * s, is: []error{broken},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				forever := make(chan struct{})
				defer close(forever) // a bubble ends with no goroutine left
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if c.cancel > 0 {
					time.AfterFunc(c.cancel, cancel)
				}
				var units []start.Unit
				for _, f := range c.units {
					units = append(units, f.unit(t, grace, forever))
				}
				begun := time.Now()
				err := start.Run(ctx, grace, units...)
				if took := time.Since(begun); took != c.took {
					t.Errorf("took %s, want %s", took, c.took)
				}
				if c.is == nil && c.text == "" && err != nil {
					t.Fatalf("a clean stop: %v", err)
				}
				for _, want := range c.is {
					if !errors.Is(err, want) {
						t.Errorf("%v is not in %v", want, err)
					}
				}
				if errors.Is(err, start.ErrStopUnfinished) != c.unfinished {
					t.Errorf("unfinished: %v", err)
				}
				if c.text != "" && (err == nil || !strings.HasPrefix(err.Error(), c.text)) {
					t.Errorf("%v, want %q", err, c.text)
				}
			})
		})
	}
}

// unfinishedRun is the error of a Run whose only Stop did not finish, as a unit that is itself a Run returns it.
func unfinishedRun(t *testing.T) error {
	t.Helper()
	return unfinishedRunWith(t, context.DeadlineExceeded)
}

// unfinishedRunWith is unfinishedRun with a Stop that says ended when its grace is over.
func unfinishedRunWith(t *testing.T, ended error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stopped := make(chan struct{})
	err := start.Run(ctx, 0, start.Unit{
		Name:  "inner",
		Serve: func() error { <-stopped; return nil },
		Stop:  func(ctx context.Context) error { close(stopped); <-ctx.Done(); return ended },
	})
	if !errors.Is(err, start.ErrStopUnfinished) {
		t.Fatalf("the inner Run: %v", err)
	}
	return err
}

// failedRun is the error of a Run whose only unit fails with err.
func failedRun(t *testing.T, err error) error {
	t.Helper()
	return start.Run(t.Context(), time.Second, start.Unit{
		Name:  "inner",
		Serve: func() error { return err },
		Stop:  func(context.Context) error { return nil },
	})
}

// A failure that is joined to the unfinished stop of a Run inside keeps all that it wraps, and does not answer to ErrStopUnfinished.
func TestRunFailureKeepsItsTypes(t *testing.T) {
	path := &fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}
	call := connect.NewError(connect.CodeUnavailable, errors.New("away"))
	err := failedRun(t, errors.Join(unfinishedRun(t), path, call))

	var gotPath *fs.PathError
	var gotCall *connect.Error
	if !errors.As(err, &gotPath) || gotPath != path || !errors.As(err, &gotCall) || gotCall != call {
		t.Errorf("the errors are not found in %v", err)
	}
	if !errors.Is(err, fs.ErrNotExist) || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("%v: %v", connect.CodeOf(err), err)
	}
	if errors.Is(err, start.ErrStopUnfinished) {
		t.Errorf("a failure answers to ErrStopUnfinished: %v", err)
	}
}

// captureDefaultLog puts the default logger into a buffer for the time of the test.
func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	return &out
}

func TestRunLogsLaterFailures(t *testing.T) {
	out := captureDefaultLog(t)
	synctest.Test(t, func(t *testing.T) {
		first, second := errors.New("the first"), errors.New("the second")
		err := start.Run(t.Context(), time.Second,
			fake{name: "a", at: time.Second, fails: first}.unit(t, time.Second, nil),
			fake{name: "b", stop: second}.unit(t, time.Second, nil))
		if !errors.Is(err, first) || errors.Is(err, second) {
			t.Errorf("%v", err)
		}
	})
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "unit=b") || !strings.Contains(got, "the second") {
		t.Errorf("the log: %s", got)
	}
}

// slowError takes its time to be read, and so holds up Run while other results arrive.
type slowError struct{ takes time.Duration }

func (e slowError) Error() string { time.Sleep(e.takes); return "slow" }
func (e slowError) Unwrap() error { return start.ErrStopUnfinished }

// A failure that has arrived when Run gives up on a Serve is not dropped. Which of the two Run sees first is left to chance, so the
// case is tried many times.
func TestRunKeepsWhatHasArrived(t *testing.T) {
	const ms = time.Millisecond
	broken, nested := errors.New("broken"), unfinishedRun(t)
	for range 40 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			// Both Stops return at once, so Run gives up after 1 s. It is busy from 500 ms to 2.5 s; the failure comes at 1.5 s.
			err := start.Run(ctx, time.Second,
				fake{name: "a", stop: nested, late: 1500 * ms, served: broken}.unit(t, time.Second, nil),
				fake{name: "b", late: 500 * ms, served: slowError{2 * time.Second}}.unit(t, time.Second, nil))
			if !errors.Is(err, broken) {
				t.Fatalf("the failure was dropped: %v", err)
			}
		})
	}
}

func TestRunIncompleteUnit(t *testing.T) {
	served := false
	whole := start.Unit{
		Name:  "whole",
		Serve: func() error { served = true; return nil },
		Stop:  func(context.Context) error { return nil },
	}
	for name, u := range map[string]start.Unit{
		"no Serve": {Name: "part", Stop: whole.Stop},
		"no Stop":  {Name: "part", Serve: whole.Serve},
	} {
		err := start.Run(t.Context(), time.Second, whole, u)
		if err == nil || !strings.HasPrefix(err.Error(), "part: ") || served {
			t.Errorf("%s: %v, served %v", name, err, served)
		}
	}
}

func TestRunNoUnits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		begun := time.Now()
		if err := start.Run(ctx, time.Second); err != nil || time.Since(begun) != time.Minute {
			t.Errorf("%v after %s", err, time.Since(begun))
		}
	})
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func TestPortTaken(t *testing.T) {
	first := listen(t)
	if second, err := net.Listen("tcp", first.Addr().String()); err == nil {
		_ = second.Close()
		t.Fatal("the port was taken twice")
	}
}

func TestRunListenerFails(t *testing.T) {
	good, bad := listen(t), listen(t)
	if err := bad.Close(); err != nil {
		t.Fatal(err)
	}
	err := start.Run(t.Context(), time.Second,
		start.HTTP("good", good, &http.Server{ReadHeaderTimeout: time.Second}),
		start.HTTP("bad", bad, &http.Server{ReadHeaderTimeout: time.Second}))
	if !errors.Is(err, net.ErrClosed) || !strings.HasPrefix(err.Error(), "bad: ") {
		t.Fatalf("%v", err)
	}
	if conn, err := net.Dial("tcp", good.Addr().String()); err == nil {
		_ = conn.Close()
		t.Error("the other listener is still open")
	}
}

// A handler that outlasts the grace is not cut off: Run says that the stop did not finish, and the answer still arrives.
func TestRunHandlerOutlastsGrace(t *testing.T) {
	ln := listen(t)
	entered, release := make(chan struct{}), make(chan struct{})
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "done")
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- start.Run(ctx, 50*time.Millisecond, start.HTTP("public", ln, server)) }()

	answer := make(chan string, 1)
	go func() {
		response, err := http.Get("http://" + ln.Addr().String()) //nolint:noctx // ends with the handler
		if err != nil {
			answer <- err.Error()
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, _ := io.ReadAll(response.Body)
		answer <- string(body)
	}()
	<-entered
	cancel()
	if err := <-result; !errors.Is(err, start.ErrStopUnfinished) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
	close(release)
	if got := <-answer; got != "done" {
		t.Errorf("the answer: %q", got)
	}
}
