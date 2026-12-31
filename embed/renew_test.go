package embed_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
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

// The renewal holds the turn and hangs: the pass that is still good is enough, and no place of a call is taken.
func TestACallDoesNotWaitForARenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, b := passed(t, func(c *embed.Config) { c.Limits.Concurrency, c.Limits.QuestionConcurrency = 1, 1 })
		b.setReference(hangs)
		defer renewing(s)()
		after(embed.DefaultCheckEvery * 3 / 4)
		if b.checked() != 2 {
			t.Fatalf("%d checks", b.checked())
		}
		atOnce(t, s, "ok")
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
