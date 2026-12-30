package age_test

import (
	"math"
	"testing"
	"time"

	"atoom.id/common/age"
	"atoom.id/common/age/agetest"
)

func TestTheAgeOfAProcessThatStoodStill(t *testing.T) {
	at := time.Now()
	if s := agetest.Step(at, time.Hour); s.Sub(at) != 0 || s.Round(0).Sub(at.Round(0)) != time.Hour {
		t.Fatalf("the test's clock does not stand still: %v %v", s.Sub(at), s.Round(0).Sub(at.Round(0)))
	}
	for name, c := range map[string]struct {
		now  time.Time
		want time.Duration
	}{
		"both clocks ran":          {at.Add(time.Minute), time.Minute},
		"the process was frozen":   {agetest.Step(at, 10*time.Minute), 10 * time.Minute},
		"the wall clock went back": {agetest.Step(at, -time.Hour), math.MaxInt64},
		// Set back by less than the time that passed: the monotonic clock says more.
		"back a little": {agetest.Step(at.Add(time.Minute), -30*time.Second), time.Minute},
		"no monotonic":  {at.Round(0).Add(time.Second), time.Second},
	} {
		if got := age.Of(c.now, at); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if got := age.Of(at, time.Time{}); got != math.MaxInt64 {
		t.Errorf("a zero time: %v", got)
	}
}
