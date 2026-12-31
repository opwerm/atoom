//go:build unix

package socket

import "syscall"

// openFiles is the soft limit of open files of the process; false when it cannot be read.
func openFiles() (uint64, bool) {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		return 0, false
	}
	return uint64(lim.Cur), true //nolint:unconvert // Cur is not a uint64 on every system
}
