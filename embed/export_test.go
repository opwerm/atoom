package embed

import "time"

// SetClock replaces the clock that says whether a passed check is still good. Before the first call.
func SetClock(s *Service, now func() time.Time) { s.texts.state.now, s.pictures.state.now = now, now }
