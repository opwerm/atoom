package nodump

import (
	"fmt"
	"syscall"
)

const prSetDumpable = 4 // PR_SET_DUMPABLE of linux/prctl.h

// Process is ProcessWith with no options: both steps are required.
func Process() error {
	_, err := ProcessWith(Options{})
	return err
}

// ProcessWith makes the process non-dumpable, so that no other process of its user reads its memory or open files, and sets its limit of
// core files to 0. A host calls it first, and does not start on an error. Both steps are always tried. missing says that the first was
// refused and that o accepts it: the host logs [Warning]. On a system that is not Linux it does nothing: a production host is Linux.
func ProcessWith(o Options) (missing bool, err error) {
	if err := setNotDumpable(); err != nil {
		if err = o.Judge(fmt.Errorf("nodump: prctl(PR_SET_DUMPABLE, 0): %w", err)); err != nil {
			return false, err
		}
		missing = true
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return missing, fmt.Errorf("nodump: setrlimit(RLIMIT_CORE, 0): %w", err)
	}
	return missing, nil
}

func setNotDumpable() error {
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
