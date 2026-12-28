package rerank

import "time"

// SetClock replaces the clock that says whether a passed check is still good. Before the first call.
func SetClock(s *Service, now func() time.Time) { s.state.now = now }
