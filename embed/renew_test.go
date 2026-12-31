package embed_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"atoom.id/embed"
)

// renewing runs Renew beside the test; stop ends it and waits for its end.
func renewing(s *embed.Service) (stop func()) {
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

// hangs answers only when its context ends.
func hangs(ctx context.Context, _ []string) (embed.Output, error) {
	<-ctx.Done()
	return fails(embed.ReasonEngine)(ctx, nil)
}

// atOnce asks a question and a document, and fails the test when one of them waited.
func atOnce(t *testing.T, s *embed.Service, reason string) {
	t.Helper()
	start := time.Now()
	_, err := ask(t.Context(), s, question, "q")
	want(t, "a question", err, reason, reason != "ok")
	_, err = documents(t, s, "d")
	want(t, "a document", err, reason, reason != "ok")
	if waited := time.Since(start); waited != 0 {
		t.Errorf("waited %v", waited)
	}
}

func TestAPassIsRenewedBeforeItRunsOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		b := script()
		c := config(b, &logs)
		s := service(t, c)
		defer renewing(s)()
		synctest.Wait()
		if b.checked() != 1 || check(s) != checked {
			t.Fatalf("at the start: %d checks, %v", b.checked(), check(s))
		}
		atOnce(t, s, "ok")
		after(embed.DefaultCheckEvery*3/4 - time.Second)
		if b.checked() != 1 {
			t.Fatalf("too soon: %d checks", b.checked())
		}
		after(time.Second)
		if b.checked() != 2 {
			t.Fatalf("at three quarters: %d checks", b.checked())
		}
		// Far past the first pass, no call has to check.
		after(embed.DefaultCheckEvery * 3 / 4 * 7)
		before := b.checked()
		atOnce(t, s, "ok")
		if before != 9 || b.checked() != before {
			t.Errorf("%d checks, then %d", before, b.checked())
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
		s, b := passed(t, func(c *embed.Config) { c.Limits.Concurrency, c.Limits.QuestionConcurrency = 1, 1 })
		f, ended := hangsOnce(gives(1, 0))
		b.setReference(f)
		defer renewing(s)()
		after(embed.DefaultCheckEvery * 3 / 4)
		if b.checked() != 2 {
			t.Fatalf("%d checks", b.checked())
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
		s, b := passed(t, func(c *embed.Config) { c.CheckEvery, c.Limits.Concurrency = 4*time.Minute, 2 })
		f, in, release := held(gives(1, 0))
		b.set("d: long", f)
		long := call(s, document, "long")
		<-in
		b.setReference(wrongServer)
		defer renewing(s)()
		after(3 * time.Minute)
		if check(s) != failed {
			t.Fatalf("%v", check(s))
		}
		atOnce(t, s, embed.ReasonDenied)
		close(release)
		want(t, "the call at work", <-long, embed.ReasonDenied, true)
		// A later renewal repairs it, with no call to ask for that.
		b.setReference(gives(1, 0))
		before := b.checked()
		after(time.Minute)
		if check(s) != checked || b.checked() != before+1 {
			t.Fatalf("%v after %d checks", check(s), b.checked()-before)
		}
		atOnce(t, s, "ok")
	})
}

// A call fails while the renewal is at work: the renewal does not make the pass good again, and the next call checks.
func TestARenewalDoesNotGiveBackALostPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, nil)
		f, in, release := held(gives(1, 0))
		b.setReference(f)
		defer renewing(s)()
		after(embed.DefaultCheckEvery * 3 / 4)
		<-in
		b.set("q: away", fails(embed.ReasonEngine))
		_, err := ask(t.Context(), s, question, "away")
		want(t, "away", err, embed.ReasonEngine, true)
		b.setReference(gives(1, 0))
		close(release)
		synctest.Wait()
		if check(s) != unchecked {
			t.Fatalf("after the older renewal: %v", check(s))
		}
		before := b.checked()
		atOnce(t, s, "ok")
		if b.checked() != before+1 {
			t.Errorf("%d checks of a call", b.checked()-before)
		}
	})
}

// A call finds the server wrong while the renewal is at work: the older pass does not undo that.
func TestARenewalDoesNotUndoAFailureFoundWhileItRan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, nil)
		f, in, release := held(gives(1, 0))
		b.setReference(f)
		defer renewing(s)()
		after(embed.DefaultCheckEvery * 3 / 4)
		<-in
		b.set("q: short", gives(1))
		_, err := ask(t.Context(), s, question, "short")
		want(t, "another length", err, embed.ReasonDenied, true)
		b.setReference(wrongServer)
		close(release)
		synctest.Wait()
		if check(s) != failed {
			t.Errorf("%v", check(s))
		}
	})
}

func TestARenewalThatCannotRunDoesNotMakeAPassLastLonger(t *testing.T) {
	// A quota says nothing of the server, so the old pass holds to its end and no longer. A server that is away is lost, so the
	// next call checks for itself.
	for reason, before := range map[string]string{embed.ReasonQuota: "ok", embed.ReasonEngine: embed.ReasonEngine} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				b := script()
				s := service(t, config(b, &logs))
				defer renewing(s)()
				synctest.Wait()
				b.setReference(fails(reason))
				after(embed.DefaultCheckEvery - time.Second)
				_, err := documents(t, s, "d")
				want(t, "before the end", err, before, before != "ok")
				after(time.Second + time.Nanosecond)
				_, err = documents(t, s, "d")
				want(t, "after the end", err, reason, true)
				// Tried again once a minute, with one line for the reason.
				tries := b.checked()
				after(10 * time.Minute)
				if got := b.checked() - tries; got != 10 {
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
		b := script()
		b.setReference(hangs)
		c := config(b, &logs)
		c.Limits = embed.DefaultLimits()
		c.Limits.WallMs = 1000
		stop := renewing(service(t, c))
		after(time.Second + time.Minute)
		if b.checked() != 2 || strings.Count(logs.String(), "could not run") != 1 {
			t.Errorf("%d checks: %s", b.checked(), logs.String())
		}
		stop()
	})
	// A stop ends a check at work and is no trouble of the server.
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		b := script()
		b.setReference(hangs)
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
		b.setReference(hangs)
		stop := renewing(s)
		after(embed.DefaultCheckEvery * 3 / 4)
		stop()
		if check(s) != checked {
			t.Errorf("%v", check(s))
		}
	})
	// With nothing to check with it waits for the stop.
	synctest.Test(t, func(t *testing.T) {
		b := script()
		c := config(b, nil)
		c.Reference, c.Logger = nil, slog.New(slog.DiscardHandler)
		stop := renewing(service(t, c))
		after(time.Hour)
		stop()
		if b.checked() != 0 {
			t.Errorf("%d checks", b.checked())
		}
	})
}

func TestThePictureCheckIsNotRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newSees()
		c := config(b, &bytes.Buffer{})
		c.PictureReference = []embed.PictureReference{{MediaType: "image/png", Data: reference, Vector: []float32{1, 0}}}
		s := service(t, c)
		stop := renewing(s)
		after(time.Hour)
		stop()
		if len(b.pictures) != 0 || check(s) != checked {
			t.Errorf("%d pictures, %v", len(b.pictures), check(s))
		}
	})
}

// The renewal of a pass that is still good is cut where the pass ends, or at the wall time when that is sooner.
func TestARenewalEndsWithItsPass(t *testing.T) {
	every := embed.DefaultCheckEvery
	for name, tc := range map[string]struct {
		wallMs uint64
		lasts  time.Duration
		checks int // of the call that comes after the pass
	}{"the end of the pass": {300_000, every / 4, 1}, "the wall time": {1000, time.Second, 0}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, b := passed(t, func(c *embed.Config) { c.Limits.WallMs = tc.wallMs })
				f, ended := hangsOnce(gives(1, 0))
				b.setReference(f)
				defer renewing(s)()
				after(every*3/4 + tc.lasts - time.Nanosecond)
				if over(ended) || check(s) != checked {
					t.Fatalf("cut too soon: %v", check(s))
				}
				after(time.Nanosecond)
				// It could not run, which is not a wrong server.
				if !over(ended) || check(s) != unchecked {
					t.Fatalf("not cut after %v: %v", tc.lasts, check(s))
				}
				// What comes after the pass does not wait: it checks for itself, or a later renewal, tried after a pause, has done it.
				after(every/4 - min(tc.lasts, every/4) + time.Nanosecond)
				before := b.checked()
				atOnce(t, s, "ok")
				if b.checked() != before+tc.checks {
					t.Errorf("%d checks", b.checked()-before)
				}
			})
		})
	}
}

// With no pass that is good, a call stops the renewal that hangs and checks for itself, as it does with no Renew.
func TestACallDoesNotWaitBehindARenewalWithNoPass(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(*testing.T, *embed.Service, *scripted)
	}{
		"at the start": {nil},
		"after a failed check": {func(t *testing.T, s *embed.Service, b *scripted) {
			b.setReference(wrongServer)
			_, err := documents(t, s, "d")
			want(t, "a wrong server", err, embed.ReasonDenied, true)
		}},
		"after a lost pass": {func(t *testing.T, s *embed.Service, b *scripted) {
			_, err := documents(t, s, "d")
			want(t, "the first call", err, "ok", false)
			b.set("q: away", fails(embed.ReasonEngine))
			_, err = ask(t.Context(), s, question, "away")
			want(t, "away", err, embed.ReasonEngine, true)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				b := script()
				s := service(t, config(b, &logs))
				if tc.lose != nil {
					tc.lose(t, s, b)
				}
				f, ended := hangsOnce(gives(1, 0))
				b.setReference(f)
				before := b.checked()
				defer renewing(s)()
				after(time.Minute)
				if b.checked() != before+1 || over(ended) {
					t.Fatalf("no renewal at work: %d checks", b.checked()-before)
				}
				logs.Reset()
				atOnce(t, s, "ok")
				if !over(ended) || b.checked() != before+2 || check(s) != checked || strings.Contains(logs.String(), "could not run") {
					t.Errorf("%d checks, %v: %s", b.checked()-before, check(s), logs.String())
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
	return func(ctx context.Context, texts []string) (embed.Output, error) {
		if taken.CompareAndSwap(false, true) {
			defer close(ended)
			return hangs(ctx, texts)
		}
		return then(ctx, texts)
	}, ended
}
