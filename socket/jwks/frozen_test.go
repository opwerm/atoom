package jwks_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"atoom.id/common/age/agetest"
	"atoom.id/socket/jwks"
)

// step freezes the process for d, or, with d below zero, sets its wall clock back.
func (c *clock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = agetest.Step(c.now, d)
}

// drop removes a key from the issuer's set.
func (i *testIssuer) drop(kid string) {
	i.set(func() { i.keys = slices.DeleteFunc(i.keys, func(k testKey) bool { return k.kid == kid }) })
}

func frozenEnv(t *testing.T, window time.Duration) (env, string) {
	t.Helper()
	e := ready(t, func(o *jwks.Options) { o.KeepLastGood = window })
	// A token that outlives the steps of the clock.
	c := e.claims()
	c["exp"] = e.clock.Now().Add(55 * time.Minute).Unix()
	return e, e.iss.mint(t, "rsa-1", nil, c)
}

// An issuer that cannot be asked: the set is used no longer than the window, by the wall clock too.
func TestTheWindowCountsWhileTheProcessIsFrozen(t *testing.T) {
	for name, step := range map[string]time.Duration{"frozen": 20 * time.Minute, "set back": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			e, tok := frozenEnv(t, 10*time.Minute)
			e.iss.set(func() { e.iss.failing = true })
			e.clock.step(step)
			if e.v.Ready() {
				t.Error("ready with a set past its window")
			}
			_, err := e.v.Verify(context.Background(), tok)
			wantErr(t, "a set past its window", err, jwks.ErrKeys)
		})
	}
}

// hold makes the issuer answer nothing until the returned function is called.
func (i *testIssuer) hold(t *testing.T) func() {
	t.Helper()
	held := make(chan struct{})
	i.set(func() { i.held = held })
	release := sync.OnceFunc(func() {
		i.set(func() { i.held = nil })
		close(held)
	})
	t.Cleanup(release)
	return release
}

// verifyAll verifies tok in n requests at once, each of which must succeed, and says how long they took.
func verifyAll(t *testing.T, e env, tok string, n int) time.Duration {
	t.Helper()
	start := time.Now()
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.v.Verify(context.Background(), tok); err != nil {
				t.Errorf("the set that is held: %v", err)
			}
		}()
	}
	wg.Wait()
	return time.Since(start)
}

// A server that runs without a pause: a set that is due is refreshed behind the requests, which do not wait.
func TestADueSetDoesNotMakeARunningServerWait(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	before := e.iss.Fetches()
	release := e.iss.hold(t)
	e.clock.Add(jwks.RefreshEvery + time.Second)
	if took := verifyAll(t, e, tok, 16); took > time.Second {
		t.Errorf("a due set held the requests for %v", took)
	}
	e.iss.drop("rsa-1")
	release()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := e.v.Verify(context.Background(), tok); err != nil {
			wantErr(t, "after the refresh", err, jwks.ErrKid)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the set was not refreshed")
		}
	}
	if e.iss.Fetches() == before {
		t.Error("no fetch")
	}
}

// A set older than twice its refresh interval, by either clock, is not verified with before it was fetched again: the key that the
// issuer took away is gone for the first request.
func TestASetPastTwiceItsIntervalIsFetchedBeforeItIsUsed(t *testing.T) {
	for name, move := range map[string]func(*clock){
		"the clock ran":          func(c *clock) { c.Add(2*jwks.RefreshEvery + time.Second) },
		"the process was frozen": func(c *clock) { c.step(2*jwks.RefreshEvery + time.Second) },
		"the clock was set back": func(c *clock) { c.step(-time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			e, tok := frozenEnv(t, 24*time.Hour)
			before := e.iss.Fetches()
			e.iss.drop("rsa-1")
			move(e.clock)
			var wg sync.WaitGroup
			for range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, err := e.v.Verify(context.Background(), tok)
					wantErr(t, "a key that the issuer took away", err, jwks.ErrKid)
				}()
			}
			wg.Wait()
			// One fetch for the old set, and at most one for the kid that is unknown after it.
			if got := e.iss.Fetches() - before; got < 1 || got > 2 {
				t.Errorf("%d fetches; want one, and at most one more for the unknown kid", got)
			}
		})
	}
}

// An issuer that does not answer: the requests wait together once in each pause between tries, and use the old set until its window ends.
func TestAnIssuerThatIsAwayIsWaitedForOnceInEachPause(t *testing.T) {
	e, tok := frozenEnv(t, time.Hour)
	release := e.iss.hold(t)
	e.clock.Add(2*jwks.RefreshEvery + time.Second)
	waited := func(what string) {
		t.Helper()
		if took := verifyAll(t, e, tok, 8); took < 1500*time.Millisecond || took > 4*time.Second {
			t.Errorf("%s: the requests took %v; want one wait of 2 s", what, took)
		}
		if took := verifyAll(t, e, tok, 8); took > time.Second {
			t.Errorf("%s: the next requests took %v; want no wait", what, took)
		}
	}
	waited("the first requests")
	e.clock.Add(jwks.RetryEvery + time.Second)
	waited("after the pause")
	e.iss.set(func() { e.iss.failing = true })
	release()
	e.clock.Add(time.Hour)
	_, err := e.v.Verify(context.Background(), tok)
	wantErr(t, "a set past its window", err, jwks.ErrKeys)
}

// A failed fetch just before the process was frozen does not hold back the next one.
func TestTheRetryPauseCountsWhileTheProcessIsFrozen(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	e.clock.Add(jwks.RefreshEvery + time.Second)
	e.iss.set(func() { e.iss.failing = true })
	if _, err := e.v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("the last set, inside its window: %v", err)
	}
	e.iss.drop("rsa-1")
	e.iss.set(func() { e.iss.failing = false })
	e.clock.step(20 * time.Minute)
	_, err := e.v.Verify(context.Background(), tok)
	wantErr(t, "a key that the issuer took away", err, jwks.ErrKid)
}

// After a freeze the first fetch may fail at once: it is tried again in the same wait, and the next try is soon.
func TestAFailedFetchAfterAFreezeIsTriedAgainSoon(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	before := e.iss.Fetches()
	e.iss.drop("rsa-1")
	e.iss.set(func() { e.iss.failing = true })
	hits := e.iss.Hits()
	e.clock.step(40 * time.Minute)
	verifyAll(t, e, tok, 8)
	if got := e.iss.Hits() - hits; got != 2 {
		t.Errorf("%d requests to the issuer; want the try and one more", got)
	}
	e.iss.set(func() { e.iss.failing = false })
	e.clock.Add(time.Second)
	_, err := e.v.Verify(context.Background(), tok)
	wantErr(t, "a second later", err, jwks.ErrKid)
	if got := e.iss.Fetches() - before; got < 1 {
		t.Error("no fetch")
	}
}

// A caller whose own time ends during the wait is answered from the set that is held.
func TestACallerWithAShortDeadlineIsAnsweredFromTheHeldSet(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	e.iss.hold(t)
	e.clock.step(2*jwks.RefreshEvery + time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := e.v.Verify(ctx, tok); err != nil {
		t.Errorf("the set that is held: %v", err)
	}
}

// A refresh that began before the process was frozen brings a set of that time: the issuer is asked once more, whether the set is past
// twice its interval or past its window.
func TestAFetchFromBeforeAFreezeIsNotEnough(t *testing.T) {
	for name, window := range map[string]time.Duration{"past twice its interval": 24 * time.Hour, "past its window": 25 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			e, tok := frozenEnv(t, window)
			before := e.iss.Fetches()
			release := e.iss.hold(t)
			e.clock.Add(jwks.RefreshEvery + time.Second)
			verifyAll(t, e, tok, 1) // starts the refresh, which the issuer holds
			e.clock.step(31 * time.Minute)
			go func() {
				time.Sleep(200 * time.Millisecond)
				release()
			}()
			verifyAll(t, e, tok, 1)
			if got := e.iss.Fetches() - before; got != 2 {
				t.Errorf("%d fetches; want the one from before the freeze and one more", got)
			}
		})
	}
}

// With a set past twice its interval and an issuer that is down, the pause between two tries doubles up to RetryEvery, and only the
// first try has a second one at once: 1 + 1 at the start, then tries after 1, 2, 4, 8, 16, 30 and 30 seconds. A freeze starts anew.
func TestAnIssuerThatIsDownIsAskedLessAndLess(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	e.iss.set(func() { e.iss.failing = true })
	e.clock.Add(2*jwks.RefreshEvery + time.Second)
	hits := e.iss.Hits()
	for range 120 {
		verifyAll(t, e, tok, 1)
		e.clock.Add(time.Second)
	}
	if got := e.iss.Hits() - hits; got != 9 {
		t.Errorf("%d requests to the issuer in 120 s; want 9", got)
	}
	hits = e.iss.Hits()
	e.clock.step(10 * time.Minute)
	verifyAll(t, e, tok, 1)
	if got := e.iss.Hits() - hits; got != 2 {
		t.Errorf("%d requests to the issuer after a freeze; want the try and one more", got)
	}
}

// A wait that was given up does not hold back the next one once a set came: that set may be older than the freeze.
func TestASetFromBeforeAFreezeAfterAGivenUpWaitIsWaitedFor(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	release := e.iss.hold(t)
	e.clock.Add(jwks.RefreshEvery + time.Second)
	verifyAll(t, e, tok, 1) // starts the refresh, which the issuer holds
	e.clock.step(31 * time.Minute)
	verifyAll(t, e, tok, 1) // waits, and gives up
	release()
	time.Sleep(300 * time.Millisecond) // the old refresh brings the set of before the freeze
	e.iss.drop("rsa-1")
	_, err := e.v.Verify(context.Background(), tok)
	wantErr(t, "a key that the issuer took away", err, jwks.ErrKid)
}

// A good fetch starts the pauses again: after an outage, a recovery and a second outage the first pause is staleRetry, not the last one
// of the first outage. Requests with an unknown kid keep the issuer asked between the two, so that no freeze is seen.
func TestAGoodFetchStartsThePausesAgain(t *testing.T) {
	e := ready(t, func(o *jwks.Options) { o.KeepLastGood = 24 * time.Hour })
	verify := func() {
		t.Helper()
		// A new token each time: the steps of the clock outlive one.
		verifyAll(t, e, e.iss.mint(t, "rsa-1", nil, e.claims()), 1)
	}
	down := func(failing bool) { e.iss.set(func() { e.iss.failing = failing }) }
	down(true)
	e.clock.Add(2*jwks.RefreshEvery + time.Second)
	for range 121 {
		verify()
		e.clock.Add(time.Second)
	}
	down(false)
	verify() // waits for the good fetch
	down(true)
	// Up to twice the interval the set is refreshed behind the requests, every RetryEvery.
	for range 2 * jwks.RefreshEvery / jwks.RetryEvery {
		verify()
		time.Sleep(20 * time.Millisecond) // the fetch behind the request ends
		unknown := e.iss.mint(t, "rsa-1", map[string]any{"kid": "made-up"}, e.claims())
		if _, err := e.v.Verify(context.Background(), unknown); err == nil {
			t.Fatal("a made-up kid verified")
		}
		e.clock.Add(jwks.RetryEvery)
	}
	hits := e.iss.Hits()
	for range 30 {
		verify()
		e.clock.Add(time.Second)
	}
	// The try and one more at once, then tries after 1, 2, 4 and 8 seconds.
	if got := e.iss.Hits() - hits; got != 6 {
		t.Errorf("%d requests to the issuer in 30 s of the second outage; want 6", got)
	}
}
