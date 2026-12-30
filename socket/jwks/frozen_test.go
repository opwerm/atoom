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
	c["exp"] = e.clock.Now().Add(30 * time.Minute).Unix()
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

// A set that is due, by either clock, is not verified with before it was fetched again: the key that the issuer took away is gone for the
// first request.
func TestADueSetIsFetchedBeforeItIsUsed(t *testing.T) {
	for name, move := range map[string]func(*clock){
		"the clock ran":          func(c *clock) { c.Add(jwks.RefreshEvery + time.Second) },
		"the process was frozen": func(c *clock) { c.step(20 * time.Minute) },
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
			// One fetch for the due set, and at most one for the kid that is unknown after it.
			if got := e.iss.Fetches() - before; got < 1 || got > 2 {
				t.Errorf("%d fetches; want one, and at most one more for the unknown kid", got)
			}
		})
	}
}

// A failed fetch just before the process was frozen does not hold back the next one.
func TestTheRetryPauseCountsWhileTheProcessIsFrozen(t *testing.T) {
	e, tok := frozenEnv(t, 24*time.Hour)
	e.clock.Add(jwks.RefreshEvery + time.Second)
	e.iss.set(func() { e.iss.failing = true })
	if _, err := e.v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("the last set, inside its window: %v", err)
	}
	e.iss.set(func() { e.iss.failing = false })
	e.iss.drop("rsa-1")
	e.clock.step(5 * time.Minute)
	_, err := e.v.Verify(context.Background(), tok)
	wantErr(t, "a key that the issuer took away", err, jwks.ErrKid)
}
