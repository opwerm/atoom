//go:build !linux

package lockedfile

// enoughMemory checks nothing outside Linux.
func enoughMemory(int) error { return nil }
