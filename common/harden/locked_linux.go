//go:build linux

package harden

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
)

// Locked is a page-aligned anonymous mapping that is locked into RAM (mlock: it is never swapped) and kept out of core dumps
// (MADV_DONTDUMP, or a process that cannot be dumped: DumpGuard says which). It is the resting place of a small secret that lives long,
// such as the PIN of a card, outside the Go heap, where a copy cannot be wiped. A Locked is safe for use by several goroutines; the slice
// that Bytes returns is not synchronised.
type Locked struct {
	mu   sync.Mutex
	m    []byte // the whole mapping, a multiple of the page size
	size int    // what the caller asked for

	guard string // DumpGuardPage or DumpGuardProcess
}

// madvise is a seam of the tests, for a kernel without the call.
var madvise = syscall.Madvise

// NewLocked maps at least size octets, rounded up to whole pages, and locks them. The octets are zero. It fails, and holds no
// mapping, when the memory cannot be mapped, locked or kept out of dumps; the message names which. A failed mlock is usually
// RLIMIT_MEMLOCK. A Locked fits the default limit (8 MiB) for a few pages, so it needs no privilege; Process falls back to the no-swap
// path when the lock of the whole process is refused, and a Locked never does.
//
// A kernel can be built without madvise (CONFIG_ADVISE_SYSCALLS), and then every advice answers ENOSYS. On that error, and on no other,
// NewLocked accepts the mapping if the process itself cannot be dumped at that moment: PR_GET_DUMPABLE is 0 and both limits of RLIMIT_CORE
// are 0, which is what Process leaves. A program that has not called Process is refused there.
func NewLocked(size int) (*Locked, error) {
	if size <= 0 {
		return nil, errors.New("harden: a locked mapping needs a size above 0")
	}
	page := syscall.Getpagesize()
	if size > (1<<31-1)-page {
		return nil, errors.New("harden: the size of a locked mapping is too large")
	}
	m, err := syscall.Mmap(-1, 0, (size+page-1)/page*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("harden: mmap: %w", err)
	}
	if err := syscall.Mlock(m); err != nil {
		_ = syscall.Munmap(m)
		return nil, fmt.Errorf("harden: mlock: %w", err)
	}
	guard, err := keepOutOfDumps(m)
	if err != nil {
		_ = syscall.Munlock(m)
		_ = syscall.Munmap(m)
		return nil, err
	}
	return &Locked{m: m, size: size, guard: guard}, nil
}

// keepOutOfDumps marks the mapping and says what keeps it out of dumps.
func keepOutOfDumps(m []byte) (guard string, err error) {
	err = madvise(m, madvDontDump)
	if err == nil {
		return DumpGuardPage, nil
	}
	err = fmt.Errorf("harden: madvise(MADV_DONTDUMP): %w", err)
	if !errors.Is(err, syscall.ENOSYS) {
		return "", err
	}
	if open := processCannotBeDumped(); open != nil {
		return "", fmt.Errorf("%w: this kernel has no madvise, and the process can be dumped (%w): call Process first", err, open)
	}
	return DumpGuardProcess, nil
}

// processCannotBeDumped reads the two flags that Process sets, and returns nil only when both are as Process leaves them.
func processCannotBeDumped() error {
	got, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prGetDumpable, 0, 0, 0, 0, 0)
	if errno != 0 {
		return fmt.Errorf("prctl(PR_GET_DUMPABLE): %w", errno)
	}
	if got != 0 {
		return fmt.Errorf("PR_GET_DUMPABLE is %d", got)
	}
	var core syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &core); err != nil {
		return fmt.Errorf("getrlimit(RLIMIT_CORE): %w", err)
	}
	if core.Cur != 0 || core.Max != 0 {
		return fmt.Errorf("RLIMIT_CORE is %d and %d", core.Cur, core.Max)
	}
	return nil
}

// DumpGuard says what keeps the mapping out of core dumps: DumpGuardPage, or DumpGuardProcess on a kernel without madvise. A host may put
// it in its log. It stays the same after Release.
func (l *Locked) DumpGuard() string { return l.guard }

// Bytes returns the octets of the mapping, as many as NewLocked was asked for. It returns nil after Release. The slice is valid until
// Release, and a use of it after Release is a fault of the program.
func (l *Locked) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		return nil
	}
	return l.m[:l.size:l.size]
}

// Wipe overwrites the whole mapping with zero. The mapping stays locked, for the next secret.
func (l *Locked) Wipe() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.m)
}

// Release wipes the mapping, unlocks it and gives it back. A second Release does nothing.
func (l *Locked) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		return
	}
	clear(l.m)
	_ = syscall.Munlock(l.m)
	_ = syscall.Munmap(l.m)
	l.m = nil
}
