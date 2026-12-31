package embed_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"atoom.id/embed"
	"atoom.id/model"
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
				// Tried again with a growing pause, with one line for the reason.
				tries := b.checked()
				after(10 * time.Minute)
				if got := b.checked() - tries; got < 1 || got > 3 {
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
	// A renewal that is given up leaves the pass as it was, whatever the backend gives then: a host may serve on.
	for name, then := range map[string]does{
		"an error":       fails(embed.ReasonEngine),
		"another vector": wrongServer,
		"a refused text": items(embed.Embedding{Refused: embed.ReasonDeclined}),
		"a killed text":  items(embed.Embedding{Refused: embed.ReasonKilled}),
		"no items":       items(),
		"a restart":      func(context.Context, []string) (embed.Output, error) { return embed.Output{Restarted: true}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				s, b := passed(t, func(c *embed.Config) { c.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
				b.setReference(func(ctx context.Context, texts []string) (embed.Output, error) {
					<-ctx.Done()
					return then(ctx, texts)
				})
				stop := renewing(s)
				after(embed.DefaultCheckEvery * 3 / 4)
				stop()
				if check(s) != checked || logs.Len() != 0 {
					t.Errorf("%v: %s", check(s), logs.String())
				}
			})
		})
	}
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

// A healthy server whose check is slow next to CheckEvery: a call pays nothing for the renewal and nothing is lost.
func TestASlowCheckCostsACallNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slow = 20 * time.Second
		takes := func(ctx context.Context, texts []string) (embed.Output, error) {
			select {
			case <-time.After(slow):
				return gives(1, 0)(ctx, texts)
			case <-ctx.Done():
				return fails(embed.ReasonEngine)(ctx, texts)
			}
		}
		b := script()
		b.setReference(takes)
		b.set("d: long", takes)
		c := config(b, &bytes.Buffer{})
		c.CheckEvery = time.Minute
		s := service(t, c)
		defer renewing(s)()
		after(50 * time.Second)
		before := b.checked() // the second renewal is at work
		start := time.Now()
		_, err := documents(t, s, "long")
		want(t, "a long call", err, "ok", false)
		if got := time.Since(start); got != slow || before != 2 || b.checked() != before || check(s) != checked {
			t.Errorf("%v, %d and %d checks, %v", got, before, b.checked()-before, check(s))
		}
	})
}

// The pause grows after each check that does not pass, up to CheckEvery, keeps to what the server asks for, and goes back at a
// pass, also one of a call.
func TestThePauseOfARenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		// What the server did and does, held for the race detector: the test changes it while the renewal pauses.
		var mu sync.Mutex
		var at []time.Duration
		var wait time.Duration
		var good bool
		set := func(f func()) {
			mu.Lock()
			defer mu.Unlock()
			f()
		}
		tried := func() (got []time.Duration) {
			set(func() { got = slices.Clone(at) })
			return got
		}
		b := script()
		b.setReference(func(ctx context.Context, texts []string) (embed.Output, error) {
			mu.Lock()
			defer mu.Unlock()
			at = append(at, time.Since(start))
			if good {
				return gives(1, 0)(ctx, texts)
			}
			return embed.Output{}, model.Refuse(embed.ReasonQuota, &model.Attempt{RetryAfter: wait})
		})
		s := service(t, config(b, &bytes.Buffer{}))
		defer renewing(s)()
		synctest.Wait()
		after(35 * time.Minute)
		m := time.Minute
		if want := []time.Duration{0, m, 3 * m, 7 * m, 15 * m, 25 * m, 35 * m}; !slices.Equal(tried(), want) {
			t.Fatalf("tries at %v", tried())
		}
		set(func() { at = nil })
		after(24 * time.Hour)
		if len(tried()) != 144 {
			t.Errorf("%d tries in a day", len(tried()))
		}
		// What the server asks for is kept to.
		set(func() { wait = 30 * m })
		after(10 * m)
		set(func() { at = nil })
		after(29 * m)
		if len(tried()) != 0 {
			t.Errorf("before what the server asked for: %v", tried())
		}
		after(11 * m)
		if len(tried()) != 1 {
			t.Errorf("after it: %v", tried())
		}
		// A call passes while the renewal pauses, and a failed call loses that pass: tried soon again, after a short pause.
		set(func() { wait, good = 0, true })
		_, err := documents(t, s, "one")
		want(t, "a call that checks", err, "ok", false)
		after(m)
		set(func() { good = false })
		b.set("q: away", fails(embed.ReasonEngine))
		_, err = ask(t.Context(), s, question, "away")
		want(t, "away", err, embed.ReasonEngine, true)
		set(func() { at = nil })
		from := time.Since(start)
		after(4*m + 30*time.Second)
		if at := tried(); len(at) != 3 || at[0]-from > m || at[1]-at[0] != m || at[2]-at[1] != 2*m {
			t.Errorf("after a pass, from %v: %v", from, at)
		}
	})
}

// A CheckEvery under a second does not make the renewal run without rest.
func TestARenewalRestsASecondAtLeast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := script()
		c := config(b, &bytes.Buffer{})
		c.CheckEvery = time.Millisecond
		s := service(t, c)
		defer renewing(s)()
		after(10 * time.Second)
		if got := b.checked(); got != 11 {
			t.Errorf("%d checks in ten seconds", got)
		}
	})
}
