//go:build !linux

package nodump

// Process does nothing on a system that is not Linux: a production host is Linux.
func Process() error { return nil }
