package seal

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/common/age/agetest"
)

// times are what the clock of a cache of one minute reads after something was put, and whether it has ended then.
func times(base time.Time) map[string]struct {
	now   time.Time
	ended bool
} {
	return map[string]struct {
		now   time.Time
		ended bool
	}{
		"inside its time":    {base.Add(59 * time.Second), false},
		"at its end":         {base.Add(time.Minute), true},
		"frozen":             {agetest.Step(base, 10*time.Minute), true},
		"the clock set back": {agetest.Step(base, -time.Hour), true},
	}
}

func TestADataKeyEndsByEitherClock(t *testing.T) {
	base := time.Now()
	ref := keyRef{scope: "s", purpose: "p", generation: 1}
	l := ref.line()
	for name, tc := range times(base) {
		now := base
		c := newCache(time.Minute, func() time.Time { return now })
		put := func() {
			now = base
			c.put(ref, []byte{1}, nil, false, nil)
			c.setGeneration(l, 2)
			now = tc.now
		}
		put()
		if got := c.get(ref) == nil; got != tc.ended {
			t.Errorf("%s: the key ended: %v", name, got)
		}
		if _, ok := c.generation(l); ok == tc.ended {
			t.Errorf("%s: the current generation is known: %v", name, ok)
		}
		put()
		// A lower generation is ignored while the one held has not ended.
		c.setGeneration(l, 1)
		if g, _ := c.generation(l); (g == 1) != tc.ended {
			t.Errorf("%s: the generation after a lower one is %d", name, g)
		}
		put()
		c.sweep()
		if _, held := c.m[ref]; held == tc.ended {
			t.Errorf("%s: the key is held after a sweep: %v", name, held)
		}
		if _, held := c.current[l]; held == tc.ended {
			t.Errorf("%s: the generation is held after a sweep: %v", name, held)
		}
	}
}

func TestAPairEndsByEitherClock(t *testing.T) {
	base := time.Now()
	ref := pairRef{scope: "s", purpose: "p", generation: 1}
	for name, tc := range times(base) {
		now := base
		c := newPairCache(time.Minute, func() time.Time { return now })
		put := func() {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			now = base
			// The end of its window is a time of the store, which has no monotonic reading.
			c.put(ref, key, "kid", base.Add(time.Hour).Round(0), &atomic.Bool{})
			now = tc.now
		}
		put()
		if got := c.get(ref) == nil; got != tc.ended {
			t.Errorf("%s: the pair ended: %v", name, got)
		}
		put()
		c.sweep()
		if _, held := c.m[ref]; held == tc.ended {
			t.Errorf("%s: the pair is held after a sweep: %v", name, held)
		}
	}
}

// A time read before the lock can lie before an entry put meanwhile, which would then be wiped as one of a clock set back.
func TestASweepReadsTheClockUnderTheLock(t *testing.T) {
	free := false
	var c *cache
	c = newCache(time.Minute, func() time.Time {
		if c.mu.TryLock() {
			free = true
			c.mu.Unlock()
		}
		return time.Now()
	})
	c.sweep()
	var p *pairCache
	p = newPairCache(time.Minute, func() time.Time {
		if p.mu.TryLock() {
			free = true
			p.mu.Unlock()
		}
		return time.Now()
	})
	p.sweep()
	if free {
		t.Error("a sweep read the clock without the lock")
	}
}
