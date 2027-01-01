package start_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
				return ctx.Err()
			}
		},
	}
}

func TestRun(t *testing.T) {
	const s = time.Second
	const grace = 10 * s
	broken := errors.New("broken")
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
