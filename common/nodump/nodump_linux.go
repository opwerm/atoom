package nodump

import (
	"fmt"
	"syscall"
)

const prSetDumpable = 4 // PR_SET_DUMPABLE of linux/prctl.h

// Process makes the process non-dumpable, so that no other process of its user reads its memory or open files, and sets its limit of
// core files to 0. A host calls it first, and does not start on an error. On a system that is not Linux it does nothing: a production
// host is Linux.
func Process() error {
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		return fmt.Errorf("nodump: prctl(PR_SET_DUMPABLE, 0): %w", errno)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return fmt.Errorf("nodump: setrlimit(RLIMIT_CORE, 0): %w", err)
	}
	return nil
}
