//go:build linux

package confine

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The walls of a child beyond its limits, as [Lock] reports them.
const (
	WallLandlock = 1 << iota
	WallSeccomp
)

// Bounds are what a process may use before it touches a file.
type Bounds struct {
	// Data is the most data memory of the process (RLIMIT_DATA), in bytes: the Go heap, the stacks and the memory of the
	// WebAssembly module together.
	Data uint64
	// CPU is the most CPU time, in seconds. The kernel kills the process there.
	CPU uint64
	// Readable lets the child go on when the kernel does not let it close its memory to the other processes of its user (EPERM).
	Readable bool
}

// openFiles is the most files the child may have open.
const openFiles = 64

// Confine sets the limits of this process: its memory and its CPU time, no file that grows, few open files and no core dump.
func Confine(b Bounds) error {
	// One thread of Go code is enough for one file, and needs less memory.
	runtime.GOMAXPROCS(1)
	// The collector works harder near the bound, before the kernel refuses memory.
	debug.SetMemoryLimit(int64(min(b.Data/2, 1<<62)))
	for _, l := range []struct {
		name  string
		which int
		value uint64
	}{
		{"core", unix.RLIMIT_CORE, 0},
		{"file size", unix.RLIMIT_FSIZE, 0},
		{"open files", unix.RLIMIT_NOFILE, openFiles},
		{"data", unix.RLIMIT_DATA, b.Data},
		{"cpu", unix.RLIMIT_CPU, b.CPU},
	} {
		if l.value == 0 && (l.which == unix.RLIMIT_DATA || l.which == unix.RLIMIT_CPU) {
			continue
		}
		if err := setLimit(l.which, l.value); err != nil {
			return fmt.Errorf("limit %s: %w", l.name, err)
		}
	}
	// Not dumpable: no core dump through a pipe, and no other process of the same user reads this one's memory.
	err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
	if b.Readable && errors.Is(err, unix.EPERM) {
		return nil
	}
	return err
}

// setLimit sets a limit, soft and hard alike, and never above the hard limit that holds already.
func setLimit(which int, value uint64) error {
	var old unix.Rlimit
	if err := unix.Getrlimit(which, &old); err != nil {
		return err
	}
	value = min(value, old.Max)
	return unix.Setrlimit(which, &unix.Rlimit{Cur: value, Max: value})
}

// Lock confines the process for good, with what the host has of Landlock ([Sandbox], which may read below readDir) and seccomp
// ([Seccomp]). It returns the walls that hold: [WallLandlock] and [WallSeccomp].
func Lock(readDir string) (uint32, error) {
	var bits uint32
	landlocked, err := Sandbox(readDir)
	if err != nil {
		return 0, err
	}
	if landlocked {
		bits |= WallLandlock
	}
	if Seccomp() {
		bits |= WallSeccomp
	}
	return bits, nil
}

// The access rights of Landlock by the version of its ABI that brought them.
const (
	fsV1 = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM
	fsV2 = unix.LANDLOCK_ACCESS_FS_REFER
	fsV3 = unix.LANDLOCK_ACCESS_FS_TRUNCATE
	fsV5 = unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
)

// Sandbox confines the whole process with Landlock: it may read below readDir and nothing else of the file system, write and run
// nothing, open no TCP connection, and reach no process outside itself by signal, ptrace or /proc. It reports false, and confines
// nothing, on a kernel without Landlock and in a program built with cgo, where Go cannot do it for every thread.
func Sandbox(readDir string) (bool, error) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || abi < 1 {
		return false, nil
	}
	attr := unix.LandlockRulesetAttr{Handled_access_fs: fsV1}
	if abi >= 2 {
		attr.Handled_access_fs |= fsV2
	}
	if abi >= 3 {
		attr.Handled_access_fs |= fsV3
	}
	if abi >= 4 {
		attr.Handled_access_net = unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP
	}
	if abi >= 5 {
		attr.Handled_access_fs |= fsV5
	}
	if abi >= 6 {
		attr.Scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | unix.LANDLOCK_SCOPE_SIGNAL
	}
	// The size tells the kernel which members there are; an older one takes only the members it knows.
	size := uintptr(8)
	switch {
	case abi >= 6:
		size = 24
	case abi >= 4:
		size = 16
	}
	ruleset, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), size, 0) //nolint:gosec // the call's argument
	if errno != 0 {
		return false, fmt.Errorf("landlock ruleset: %w", errno)
	}
	defer func() { _ = unix.Close(int(ruleset)) }()
	if readDir != "" {
		dir, err := unix.Open(readDir, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return false, fmt.Errorf("landlock: %w", err)
		}
		defer func() { _ = unix.Close(dir) }()
		rule := unix.LandlockPathBeneathAttr{
			Allowed_access: unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR,
			Parent_fd:      int32(dir), //nolint:gosec // a file descriptor
		}
		if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, ruleset, unix.LANDLOCK_RULE_PATH_BENEATH,
			uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 { //nolint:gosec // the call's argument
			return false, fmt.Errorf("landlock rule: %w", errno)
		}
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); errno != 0 {
		if errno == syscall.ENOTSUP {
			return false, nil
		}
		return false, fmt.Errorf("no new privileges: %w", errno)
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_LANDLOCK_RESTRICT_SELF, ruleset, 0, 0); errno != 0 {
		return false, fmt.Errorf("landlock restrict: %w", errno)
	}
	return true, nil
}
