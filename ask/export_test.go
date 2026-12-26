package ask

import (
	"sync/atomic"
	"time"
)

// JumpWall moves the wall clock of the service ahead of its monotonic one, as a sleep of the machine does: the returned function
// adds to the difference.
func (s *Service) JumpWall() func(time.Duration) {
	var ahead atomic.Int64
	s.wall = func(t time.Time) time.Time { return t.Round(0).Add(time.Duration(ahead.Load())) }
	return func(d time.Duration) { ahead.Add(int64(d)) }
}
