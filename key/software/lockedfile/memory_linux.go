package lockedfile

import (
	"bytes"
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	// memoryMargin is what the Go heap may take beside scrypt's table: it grows in arenas of 64 MiB, which are locked whole.
	memoryMargin = 128 << 20
	capIPCLock   = 14 // CAP_IPC_LOCK of linux/capability.h
)

// enoughMemory returns ErrMemory when the process locks its future memory and RLIMIT_MEMLOCK has no room for a scrypt step of cost logN:
// the Go runtime would end the process when its heap cannot grow. What an earlier call left in the Go heap counts as used, so this refuses
// early rather than late. A number that cannot be read refuses nothing. A memory limit of a cgroup is not checked.
func enoughMemory(logN int) error {
	// A new mapping is locked exactly when the process locked its future memory: msync says so for one page, whatever else is locked
	// (a harden.Locked page is not the future).
	page, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if errors.Is(err, unix.EAGAIN) {
		return ErrMemory // the lock limit is reached: even one page does not fit
	}
	if err != nil {
		return nil
	}
	locked := errors.Is(unix.Msync(page, unix.MS_INVALIDATE), unix.EBUSY)
	_ = unix.Munmap(page)
	if !locked {
		return nil
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err != nil || limit.Cur == ^uint64(0) {
		return nil
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return nil
	}
	used, okUsed := field(status, "VmLck:", 10)
	capabilities, okCap := field(status, "CapEff:", 16)
	if !okUsed || !okCap || capabilities&(1<<capIPCLock) != 0 {
		return nil
	}
	if used*1024+(uint64(1024)<<logN)+memoryMargin > limit.Cur {
		return ErrMemory
	}
	return nil
}

// field is the number after a name of /proc/self/status.
func field(status []byte, name string, base int) (uint64, bool) {
	for line := range bytes.Lines(status) {
		if rest, ok := bytes.CutPrefix(line, []byte(name)); ok {
			words := bytes.Fields(rest)
			if len(words) == 0 {
				return 0, false
			}
			n, err := strconv.ParseUint(string(words[0]), base, 64)
			return n, err == nil
		}
	}
	return 0, false
}
