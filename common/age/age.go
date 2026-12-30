// Package age says how old something is in a process that may stand still, so that what has a limit is not used past it.
//
// Go's monotonic clock, which time.Since and a comparison of two times of time.Now use, does not advance while a process is frozen (AWS
// Lambda, between two calls) or a machine sleeps. The wall clock does, but it can be set back. Neither alone is safe for a limit.
package age

import (
	"math"
	"time"
)

// Of is how old at is at now: the longer of the age by the monotonic clock and the age by the wall clock. When the wall clock of now
// reads before at, it was set back and the age is not known: Of is then the longest duration there is, past every limit. A zero at is
// past every limit too.
func Of(now, at time.Time) time.Duration {
	// Round(0) takes the monotonic reading off a time.
	wall := now.Round(0).Sub(at.Round(0))
	if wall < 0 {
		return math.MaxInt64
	}
	return max(wall, now.Sub(at))
}
