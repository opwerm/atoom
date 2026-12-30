package service

import (
	"log/slog"
	"testing"
	"time"
)

// The clock of the count is read under its lock: a request that read it before could open its window before one that is counted already,
// and end that window.
func TestTheClockOfTheCountIsReadUnderTheLock(t *testing.T) {
	calls := &tally{logger: func() *slog.Logger { return slog.New(slog.DiscardHandler) }}
	calls.now = func() time.Time {
		if calls.mu.TryLock() {
			calls.mu.Unlock()
			t.Error("the clock is read with the lock free")
		}
		return time.Now()
	}
	calls.add("/atoom.seal.v1alpha1.SealService/Seal", false, nil)
}
