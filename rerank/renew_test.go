package rerank_test

import (
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"atoom.id/rerank"
)

// renewing runs Renew beside the test; stop ends it and waits for its end.
func renewing(s *rerank.Service) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Renew(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// after lets the fake clock of a synctest run on, and everything that it woke come to rest.
func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// checksOf counts the requests of the check since the last set.
func checksOf(b *server) (n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, got := range b.got {
		if got[0] == "check" {
			n++
		}
	}
	return n
}

// hangs answers only when its context ends.
func hangs(ctx context.Context, q string, c []string) (rerank.Output, error) {
	<-ctx.Done()
	return fails(rerank.ReasonEngine)(ctx, q, c)
}

// held answers as then does, once release is closed; in is closed when the request arrived. It takes one request.
func held(then does) (f does, in, release chan struct{}) {
	in, release = make(chan struct{}), make(chan struct{})
	return func(ctx context.Context, q string, c []string) (rerank.Output, error) {
		close(in)
		<-release
		return then(ctx, q, c)
	}, in, release
}

// atOnce asks, and fails the test when the call waited.
func atOnce(t *testing.T, s *rerank.Service, reason string) {
	t.Helper()
	start := time.Now()
	_, err := ask(t.Context(), s, "q", "one")
	want(t, "a call", err, reason, reason != "ok")
	if waited := time.Since(start); waited != 0 {
		t.Errorf("waited %v", waited)
	}
}

// passed is a service that has passed its check, over a server that a test drives.
func passed(t *testing.T, change func(*rerank.Config)) (*rerank.Service, *server) {
	t.Helper()
	b := newServer()
	c := config(b, &bytes.Buffer{})
	if change != nil {
		change(&c)
	}
	s := service(t, c)
	atOnce(t, s, "ok")
	b.set(nil, nil)
	return s, b
}

func TestAPassIsRenewedBeforeItRunsOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		b := newServer()
		s := service(t, config(b, &logs))
		defer renewing(s)()
		synctest.Wait()
		if checksOf(b) != 1 || state(s) != checked {
			t.Fatalf("at the start: %d checks, %v", checksOf(b), state(s))
		}
		atOnce(t, s, "ok")
		after(rerank.DefaultCheckEvery*3/4 - time.Second)
		if checksOf(b) != 1 {
			t.Fatalf("too soon: %d checks", checksOf(b))
		}
		after(time.Second)
		if checksOf(b) != 2 {
			t.Fatalf("at three quarters: %d checks", checksOf(b))
		}
		// Far past the first pass, no call has to check.
		after(rerank.DefaultCheckEvery * 3 / 4 * 7)
		before := checksOf(b)
		atOnce(t, s, "ok")
		if before != 9 || checksOf(b) != before {
			t.Errorf("%d checks, then %d", before, checksOf(b))
		}
		if got := strings.Count(logs.String(), "passed ahead of time"); got != 9 {
			t.Errorf("%d lines: %s", got, logs.String())
		}
	})
}

// The renewal holds the turn and hangs: the pass that is still good is enough, the renewal is left at work, and no place of a call is
// taken.
func TestACallDoesNotWaitForARenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, func(c *rerank.Config) {
			c.Limits = rerank.DefaultLimits()
			c.Limits.Concurrency = 1
		})
		f, ended := hangsOnce(down)
		b.set(f, nil)
		defer renewing(s)()
		after(rerank.DefaultCheckEvery * 3 / 4)
		if checksOf(b) != 1 {
			t.Fatalf("%d checks", checksOf(b))
		}
		atOnce(t, s, "ok")
		if over(ended) {
			t.Error("the renewal was given up")
		}
	})
}

func TestARenewalThatFailsDeniesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Renewed before the wall time of the call at work is over.
		s, b := passed(t, func(c *rerank.Config) { c.CheckEvery = 4 * time.Minute })
		f, in, release := held(down)
		b.set(nil, func(ctx context.Context, q string, c []string) (rerank.Output, error) {
			if q == "long" {
				return f(ctx, q, c)
			}
			return down(ctx, q, c)
		})
		long := make(chan error, 1)
		go func() {
			_, err := ask(context.Background(), s, "long", "one")
			long <- err
		}()
		<-in
		b.set(values(0, 1), nil)
		defer renewing(s)()
		after(3 * time.Minute)
		if state(s) != failed {
			t.Fatalf("%v", state(s))
		}
		atOnce(t, s, rerank.ReasonDenied)
		close(release)
		want(t, "the call at work", <-long, rerank.ReasonDenied, true)
		// A later renewal repairs it, with no call to ask for that.
		b.set(down, nil)
		after(time.Minute)
		if state(s) != checked || checksOf(b) != 1 {
			t.Fatalf("%v after %d checks", state(s), checksOf(b))
		}
		atOnce(t, s, "ok")
	})
}

// A call fails while the renewal is at work: the renewal does not make the pass good again, and the next call checks.
func TestARenewalDoesNotGiveBackALostPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, nil)
		f, in, release := held(down)
		b.set(f, nil)
		defer renewing(s)()
		after(rerank.DefaultCheckEvery * 3 / 4)
		<-in
		b.set(down, fails(rerank.ReasonEngine))
		_, err := ask(t.Context(), s, "away", "one")
		want(t, "away", err, rerank.ReasonEngine, true)
		b.set(nil, down)
		close(release)
		synctest.Wait()
		if state(s) != unchecked {
			t.Fatalf("after the older renewal: %v", state(s))
		}
		atOnce(t, s, "ok")
		if checksOf(b) != 1 {
			t.Errorf("%d checks of a call", checksOf(b))
		}
	})
}

// The server is found wrong while the renewal is at work: the older pass does not undo that. The port has one check only, so the
// failure is set as a check in front of a call would set it.
func TestARenewalDoesNotUndoAFailureFoundWhileItRan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, nil)
		f, in, release := held(down)
		b.set(f, nil)
		defer renewing(s)()
		after(rerank.DefaultCheckEvery * 3 / 4)
		<-in
		rerank.Fail(s)
		b.set(values(0, 1), nil)
		close(release)
		synctest.Wait()
		if state(s) != failed {
			t.Errorf("%v", state(s))
		}
	})
}

func TestARenewalThatCannotRunDoesNotMakeAPassLastLonger(t *testing.T) {
	// A quota says nothing of the server, so the old pass holds to its end and no longer. A server that is away is lost, so the
	// next call checks for itself.
	for reason, before := range map[string]string{rerank.ReasonQuota: "ok", rerank.ReasonEngine: rerank.ReasonEngine} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				b := newServer()
				s := service(t, config(b, &logs))
				defer renewing(s)()
				synctest.Wait()
				b.set(fails(reason), nil)
				after(rerank.DefaultCheckEvery - time.Second)
				_, err := ask(t.Context(), s, "q", "one")
				want(t, "before the end", err, before, before != "ok")
				after(time.Second + time.Nanosecond)
				_, err = ask(t.Context(), s, "q", "one")
				want(t, "after the end", err, reason, true)
				// Tried again once a minute, with one line for the reason.
				tries := checksOf(b)
				after(10 * time.Minute)
				if got := checksOf(b) - tries; got != 10 {
					t.Errorf("%d tries in ten minutes", got)
				}
				if got := strings.Count(logs.String(), "could not run"); got != 1 {
					t.Errorf("%d lines: %s", got, logs.String())
				}
			})
		})
	}
}

func TestARenewalIsHeldToTheWallTimeAndToTheStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		b := newServer()
		b.check = hangs
		c := config(b, &logs)
		c.Limits = rerank.DefaultLimits()
		c.Limits.WallMs = 1000
		stop := renewing(service(t, c))
		after(time.Second + time.Minute)
		if checksOf(b) != 2 || strings.Count(logs.String(), "could not run") != 1 {
			t.Errorf("%d checks: %s", checksOf(b), logs.String())
		}
		stop()
	})
	// A stop ends a check at work and is no trouble of the server.
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		b := newServer()
		b.check = hangs
		stop := renewing(service(t, config(b, &logs)))
		synctest.Wait()
		start := time.Now()
		stop()
		if time.Since(start) != 0 || logs.Len() != 0 {
			t.Errorf("after %v: %s", time.Since(start), logs.String())
		}
	})
	// A renewal that is stopped leaves the pass as it was: a host may serve on.
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, nil)
		b.set(hangs, nil)
		stop := renewing(s)
		after(rerank.DefaultCheckEvery * 3 / 4)
		stop()
		if state(s) != checked {
			t.Errorf("%v", state(s))
		}
	})
	// With nothing to check with it waits for the stop.
	synctest.Test(t, func(t *testing.T) {
		b := newServer()
		c := config(b, nil)
		c.Checks = nil
		stop := renewing(service(t, c))
		after(time.Hour)
		stop()
		if len(b.calls()) != 0 {
			t.Errorf("%q", b.calls())
		}
	})
}

// The renewal of a pass that is still good is cut where the pass ends, or at the wall time when that is sooner.
func TestARenewalEndsWithItsPass(t *testing.T) {
	every := rerank.DefaultCheckEvery
	for name, tc := range map[string]struct {
		wallMs uint64
		lasts  time.Duration
		checks int // of the call that comes after the pass
	}{"the end of the pass": {300_000, every / 4, 1}, "the wall time": {1000, time.Second, 0}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, b := passed(t, func(c *rerank.Config) {
					c.Limits = rerank.DefaultLimits()
					c.Limits.WallMs = tc.wallMs
				})
				f, ended := hangsOnce(down)
				b.set(f, nil)
				defer renewing(s)()
				after(every*3/4 + tc.lasts - time.Nanosecond)
				if over(ended) || state(s) != checked {
					t.Fatalf("cut too soon: %v", state(s))
				}
				after(time.Nanosecond)
				// It could not run, which is not a wrong server.
				if !over(ended) || state(s) != unchecked {
					t.Fatalf("not cut after %v: %v", tc.lasts, state(s))
				}
				// What comes after the pass does not wait: it checks for itself, or a later renewal, tried after a pause, has done it.
				after(every/4 - min(tc.lasts, every/4) + time.Nanosecond)
				before := checksOf(b)
				atOnce(t, s, "ok")
				if checksOf(b) != before+tc.checks {
					t.Errorf("%d checks", checksOf(b)-before)
				}
			})
		})
	}
}

// With no pass that is good, a call stops the renewal that hangs and checks for itself, as it does with no Renew.
func TestACallDoesNotWaitBehindARenewalWithNoPass(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(*testing.T, *rerank.Service, *server)
	}{
		"at the start": {nil},
		"after a failed check": {func(t *testing.T, s *rerank.Service, b *server) {
			b.set(values(0, 1), nil)
			_, err := ask(t.Context(), s, "q", "one")
			want(t, "a wrong server", err, rerank.ReasonDenied, true)
		}},
		"after a lost pass": {func(t *testing.T, s *rerank.Service, b *server) {
			atOnce(t, s, "ok")
			b.set(nil, fails(rerank.ReasonEngine))
			_, err := ask(t.Context(), s, "q", "one")
			want(t, "away", err, rerank.ReasonEngine, true)
			b.set(nil, down)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				b := newServer()
				s := service(t, config(b, &logs))
				if tc.lose != nil {
					tc.lose(t, s, b)
				}
				f, ended := hangsOnce(down)
				b.set(f, nil)
				before := checksOf(b)
				defer renewing(s)()
				after(time.Minute)
				if checksOf(b) != before+1 || over(ended) {
					t.Fatalf("no renewal at work: %d checks", checksOf(b)-before)
				}
				logs.Reset()
				atOnce(t, s, "ok")
				if !over(ended) || checksOf(b) != before+2 || state(s) != checked || strings.Contains(logs.String(), "could not run") {
					t.Errorf("%d checks, %v: %s", checksOf(b)-before, state(s), logs.String())
				}
			})
		})
	}
}

// over says that the channel is closed.
func over(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// hangsOnce hangs the first request until its context ends, and closes ended then; every later one is answered by then.
func hangsOnce(then does) (f does, ended chan struct{}) {
	ended = make(chan struct{})
	var taken atomic.Bool
	return func(ctx context.Context, q string, c []string) (rerank.Output, error) {
		if taken.CompareAndSwap(false, true) {
			defer close(ended)
			return hangs(ctx, q, c)
		}
		return then(ctx, q, c)
	}, ended
}
