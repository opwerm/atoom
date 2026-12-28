//go:build linux

package harden

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// newLockedOrSkip makes a mapping, or skips when this environment forbids locking memory (a container with a tiny RLIMIT_MEMLOCK).
// A skip is not a pass: it prints why.
func newLockedOrSkip(t *testing.T, size int) *Locked {
	t.Helper()
	l, err := NewLocked(size)
	if err != nil {
		if strings.Contains(err.Error(), "mlock") {
			t.Skipf("SKIP: mlock is not allowed here: %v", err)
		}
		t.Fatal(err)
	}
	return l
}

// mappingFlags finds the mapping of /proc/self/smaps that holds addr and returns its VmFlags line. found is false when no mapping
// holds it. ok is false when the kernel's answer cannot be read, or is an emulated kernel's (QEMU user mode has no VmFlags).
func mappingFlags(t *testing.T, addr uintptr) (flags string, found, ok bool) {
	t.Helper()
	b, err := os.ReadFile("/proc/self/smaps")
	if err != nil {
		return "", false, false
	}
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && strings.Contains(f[0], "-") && len(f[1]) == 4 {
			lo, hi, cut := strings.Cut(f[0], "-")
			start, e1 := strconv.ParseUint(lo, 16, 64)
			end, e2 := strconv.ParseUint(hi, 16, 64)
			in = cut && e1 == nil && e2 == nil && uint64(addr) >= start && uint64(addr) < end
			continue
		}
		if in && strings.HasPrefix(line, "VmFlags:") {
			return line, true, strings.Contains(line, " me")
		}
	}
	return "", false, bytes.Contains(b, []byte("VmFlags:"))
}

func TestALockedMappingHoldsWhatIsWrittenAndWipesToZero(t *testing.T) {
	l := newLockedOrSkip(t, 100)
	defer l.Release()
	b := l.Bytes()
	if len(b) != 100 || cap(b) != 100 {
		t.Fatalf("len %d, cap %d, want 100 and 100", len(b), cap(b))
	}
	if !bytes.Equal(b, make([]byte, 100)) {
		t.Fatal("a new mapping is not zero")
	}
	copy(b, "a secret that is sixteen octets or more")
	if got := l.Bytes(); !bytes.HasPrefix(got, []byte("a secret")) {
		t.Fatalf("Bytes after a write = %q", got)
	}
	l.Wipe()
	if !bytes.Equal(b, make([]byte, 100)) {
		t.Fatal("the mapping still holds bytes after Wipe")
	}
	if l.Bytes() == nil {
		t.Fatal("Wipe released the mapping")
	}
}

func TestALockedMappingIsRoundedUpToWholePagesAndWipedWhole(t *testing.T) {
	l := newLockedOrSkip(t, 1)
	defer l.Release()
	if len(l.m) == 0 || len(l.m)%os.Getpagesize() != 0 {
		t.Fatalf("the mapping is %d octets, not whole pages", len(l.m))
	}
	// Octets beyond the size the caller asked for are in the mapping too, and Wipe clears them.
	l.m[len(l.m)-1] = 0xff
	l.Wipe()
	if !bytes.Equal(l.m, make([]byte, len(l.m))) {
		t.Fatal("Wipe left bytes in the tail of the mapping")
	}
}

func TestALockedMappingIsReallyLockedAndOutOfCoreDumps(t *testing.T) {
	l := newLockedOrSkip(t, 64)
	defer l.Release()
	// The kernel says so: the mapping is Locked (lo) and marked out of dumps (dd) in smaps.
	flags, found, ok := mappingFlags(t, uintptr(unsafe.Pointer(&l.Bytes()[0]))) //nolint:gosec // the address of the mapping, to find it in smaps
	if !ok || !found {
		t.Skip("SKIP: /proc/self/smaps has no flags for the mapping (an emulated kernel, as under QEMU, or no /proc)")
	}
	if !strings.Contains(flags, " lo") || !strings.Contains(flags, " dd") {
		t.Fatalf("the mapping has %q, want lo and dd", flags)
	}
}

func TestReleaseWipesUnmapsAndMayBeRepeated(t *testing.T) {
	l := newLockedOrSkip(t, 64)
	b := l.Bytes()
	addr := uintptr(unsafe.Pointer(&b[0])) //nolint:gosec // the address of the mapping, to look for it in smaps after Release
	if _, found, ok := mappingFlags(t, addr); !ok || !found {
		l.Release()
		t.Skip("SKIP: /proc/self/smaps has no flags for the mapping (an emulated kernel, as under QEMU, or no /proc)")
	}
	l.Release()
	if l.Bytes() != nil {
		t.Fatal("Bytes after Release is not nil")
	}
	if _, found, _ := mappingFlags(t, addr); found {
		t.Fatal("the mapping is still in /proc/self/smaps after Release")
	}
	l.Release() // a second Release does nothing
	l.Wipe()    // and neither does a Wipe
}

func TestALockedMappingNeedsASize(t *testing.T) {
	for _, size := range []int{0, -1, math.MaxInt} {
		if l, err := NewLocked(size); err == nil {
			l.Release()
			t.Errorf("NewLocked(%d) succeeded", size)
		}
	}
}

// lockedChild is a child of TestAKernelWithoutMadvise: it closes itself to dumps as far as the mode says, with a madvise that answers as
// the mode says, and prints what NewLocked did. It ends the process.
func lockedChild(mode string) {
	closed, answer, _ := strings.Cut(mode, "/")
	switch answer {
	case "ENOSYS":
		madvise = func([]byte, int) error { return syscall.ENOSYS }
	case "EINVAL":
		madvise = func([]byte, int) error { return syscall.EINVAL }
	}
	var err error
	if closed == "both" || closed == "dumpable" {
		_, err = setNonDumpable()
	}
	if err == nil && (closed == "both" || closed == "core") {
		_, err = setNoCoreFile()
	}
	if err == nil && closed == "soft-core" {
		if _, err = setNonDumpable(); err == nil {
			err = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 4096})
		}
	}
	if err != nil {
		fmt.Println("SETUP", err)
		os.Exit(0)
	}
	l, err := NewLocked(64)
	if err != nil {
		fmt.Println("REFUSED", err)
		os.Exit(0)
	}
	copy(l.Bytes(), "a secret")
	fmt.Println("GUARD", l.DumpGuard())
	l.Release()
	os.Exit(0)
}

func TestAKernelWithoutMadvise(t *testing.T) {
	newLockedOrSkip(t, 64).Release() // mlock is required in every case
	for _, c := range []struct{ mode, want string }{
		{"both/ENOSYS", "GUARD " + DumpGuardProcess},
		{"none/ENOSYS", "REFUSED harden: madvise(MADV_DONTDUMP): function not implemented: this kernel has no madvise, and the process can be dumped (PR_GET_DUMPABLE is 1): call Process first"},
		{"core/ENOSYS", "(PR_GET_DUMPABLE is 1)"},
		{"dumpable/ENOSYS", "(RLIMIT_CORE is "},
		{"soft-core/ENOSYS", "(RLIMIT_CORE is 0 and 4096)"},
		{"both/EINVAL", "REFUSED harden: madvise(MADV_DONTDUMP): invalid argument"},
		{"both/real", "GUARD " + DumpGuardPage},
		{"none/real", "GUARD " + DumpGuardPage},
	} {
		t.Run(c.mode, func(t *testing.T) {
			t.Parallel() // each case is a process of its own
			if c.mode == "dumpable/ENOSYS" {
				var core syscall.Rlimit
				if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &core); err != nil || core.Max == 0 {
					t.Skipf("SKIP: the hard limit of core files is 0 here already (%v)", err)
				}
			}
			if c.mode == "soft-core/ENOSYS" {
				var core syscall.Rlimit
				if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &core); err != nil || core.Max < 4096 {
					t.Skipf("SKIP: the hard limit of core files is below 4096 here already (%v)", err)
				}
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$") //nolint:gosec // this test binary again, as its own child
			cmd.Env = append(os.Environ(), childEnv+"=locked:"+c.mode)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if got := strings.TrimSpace(string(out)); !strings.Contains(got, c.want) || strings.HasPrefix(c.want, "GUARD") && got != c.want {
				t.Errorf("the child printed %q, want %q", got, c.want)
			}
		})
	}
}
