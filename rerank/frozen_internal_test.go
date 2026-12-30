package rerank

import (
	"testing"
	"time"

	"atoom.id/common/age/agetest"
)

// A pass of the check gets old by the wall clock too: the monotonic one stands still in a frozen process.
func TestAPassGetsOldWhileTheProcessIsFrozen(t *testing.T) {
	for name, step := range map[string]time.Duration{"frozen": 20 * time.Minute, "set back": -time.Hour} {
		base := time.Now()
		now := base
		p := &scoreState{now: func() time.Time { return now }, every: 10 * time.Minute}
		p.pass(p.start())
		if !p.good() {
			t.Fatalf("%s: a new pass is not good", name)
		}
		now = agetest.Step(base, step)
		if p.good() {
			t.Errorf("%s: the pass is still good", name)
		}
	}
}
