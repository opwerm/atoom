//go:build !unix

package socket

// openFiles is the soft limit of open files of the process; false when it cannot be read, as here.
func openFiles() (uint64, bool) { return 0, false }
