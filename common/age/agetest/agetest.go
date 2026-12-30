// Package agetest makes the times of a process that was frozen, for the tests of what has a limit in time.
package agetest

import (
	"time"
	"unsafe"
)

// Step is t with its wall clock moved by d, whole seconds, and its monotonic reading as it was: what a process reads after it was
// frozen for d, or, with d below zero, after its wall clock was set back. t is a time of time.Now, or one made from it with Add.
func Step(t time.Time, d time.Duration) time.Time {
	// The first word of a time.Time with a monotonic reading holds the wall seconds above 30 bits.
	*(*uint64)(unsafe.Pointer(&t)) += uint64(int64(d/time.Second) << 30) //nolint:gosec // a clock of a test
	return t
}
