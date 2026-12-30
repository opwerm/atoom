package service

import (
	"context"
	"time"
)

// SetSleep replaces the wait after "too many".
func (s *Service) SetSleep(f func(context.Context, time.Duration) error) { s.sleep = f }

// SetClock replaces the time of the waits after "too many".
func (s *Service) SetClock(now func() time.Time) { s.clock = now }

// SetIdle makes the drivers made from now on close an idle connection after d, until the returned function is called.
func SetIdle(d time.Duration) func() {
	old := idleConnTimeout
	idleConnTimeout = d
	return func() { idleConnTimeout = old }
}

// Address is the address of a context of the port.
var Address = address

// Current is the place in the list of the address in use.
func (s *Service) Current() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// Pending is the number of opens that wait to be sent.
func (s *Service) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// SetCallClock replaces the clock of the count of the calls.
func (s *Service) SetCallClock(now func() time.Time) { s.calls.now = now }

// Slots is the number of calls that hold a slot.
func (s *Service) Slots() int { return len(s.slots) }
