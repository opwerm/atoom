package usbhidtest

import (
	"sync"
	"time"
)

// Clock is a virtual clock. It moves only when Advance or Set is called, here by the simulated key; it never reads the machine's
// clock. It satisfies ctaphid.Clock and is safe for use from several goroutines.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a Clock that starts at 2030-01-01T00:00:00Z.
func NewClock() *Clock {
	return &Clock{now: time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)}
}

// Now returns the time of the clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// reach moves the clock to t, and leaves it when it is past t already: several keys may share a clock, and one of them must not
// take the time of another back.
func (c *Clock) reach(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.now) {
		c.now = t
	}
}

// Set puts the clock at t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}
