package lockedfile

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"atoom.id/common/harden"
	"atoom.id/key/purpose"
)

const (
	childFile  = "ATOOM_LOCKEDFILE_FILE"
	childKeyID = "ATOOM_LOCKEDFILE_KEYID"
	childRoom  = "ATOOM_LOCKEDFILE_ROOM" // "": no change; "unlimited"; "small", "large": the lock limit above what the process holds
	childCheck = "ATOOM_LOCKEDFILE_NOCHECK"
)

// TestHardenedChild is the process of the tests below: it sets its memory lock limit, hardens itself and opens the file.
func TestHardenedChild(t *testing.T) {
	path := os.Getenv(childFile)
	if path == "" {
		t.Skip("a child of TestHardened")
	}
	room := os.Getenv(childRoom)
	set := func(n uint64) {
		if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Cur: n, Max: n}); err != nil {
			var have unix.Rlimit
			_ = unix.Getrlimit(unix.RLIMIT_MEMLOCK, &have)
			t.Skipf("CHILD-SKIP NOT TESTED HERE: the hard RLIMIT_MEMLOCK is %d bytes, and this locked-memory case needs %d", have.Max, n)
		}
	}
	switch room {
	case "unlimited":
		set(^uint64(0))
	case "small", "large":
		status, err := os.ReadFile("/proc/self/status")
		if err != nil {
			t.Fatal(err)
		}
		size, ok := field(status, "VmSize:", 10)
		if !ok {
			t.Fatal("no VmSize")
		}
		above := uint64(96 << 20)
		if room == "large" {
			above = 1 << 30
		}
		set(size*1024 + above)
	}
	report, err := harden.Process()
	if err != nil {
		t.Fatal(err)
	}
	t.Log("CHILD memory path:", report.MemoryPath)
	if room != "" && report.MemoryPath != harden.MemoryMlocked {
		t.Skip("CHILD-SKIP NOT TESTED HERE: harden did not lock the memory")
	}
	if os.Getenv(childCheck) != "" {
		checkMemory = func(int) error { return nil }
	}
	_, err = Open(path, purpose.ES384, os.Getenv(childKeyID), pass(), Options{})
	switch {
	case errors.Is(err, ErrMemory):
		t.Log("CHILD ErrMemory")
	case err != nil:
		t.Fatal(err)
	default:
		t.Log("CHILD opened")
	}
}

// skipLine is the line of a child that says why its case was not run.
func skipLine(out string) string {
	line, _, _ := strings.Cut(out[strings.Index(out, "CHILD-SKIP"):], "\n")
	return line
}

func child(t *testing.T, path, keyID, room string, noCheck bool) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHardenedChild$", "-test.v") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), childFile+"="+path, childKeyID+"="+keyID, childRoom+"="+room)
	if noCheck {
		cmd.Env = append(cmd.Env, childCheck+"=1")
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// notTested skips a locked-memory case, or fails it where the run says that the machine must be able to lock: CI sets it.
func notTested(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("ATOOM_REQUIRE_LOCKED_MEMORY") == "1" {
		t.Fatal("ATOOM_REQUIRE_LOCKED_MEMORY is set: ", why)
	}
	t.Skip(why)
}

// underRace is why a case with a finite lock limit is not run under the race detector: it maps far more memory than the program, and such
// a process dies of that before it shows anything about this package. CI runs these cases a second time without it (just go-test-locked).
const underRace = "a finite lock limit and the race detector do not go together: run without -race"

// A hardened process opens a file. What it does with the lock limit of the machine that runs the test is logged; the cases that lock the
// memory need a hard limit above the size of the process, or CAP_SYS_RESOURCE, and are skipped without (see notTested).
func TestHardened(t *testing.T) {
	if testing.CoverMode() != "" {
		t.Skip("a child of a covered binary")
	}
	path, keyID := realFile(t)
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err != nil {
		t.Fatal(err)
	}
	t.Run("as this machine is", func(t *testing.T) {
		out, err := child(t, path, keyID, "", false)
		t.Logf("lock limit %d\n%s", limit.Cur, out)
		if strings.Contains(out, "harden: memory-lock") {
			notTested(t, "this machine has none of the three memory paths of harden")
		}
		if err != nil || (!strings.Contains(out, "CHILD opened") && !strings.Contains(out, "CHILD ErrMemory")) {
			t.Error(err)
		}
	})
	for _, c := range []struct {
		name, room, want string
	}{
		{"unlimited", "unlimited", "CHILD opened"},
		{"locked with room", "large", "CHILD opened"},
		{"locked without room", "small", "CHILD ErrMemory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if raceDetector && c.room != "unlimited" {
				t.Skip(underRace)
			}
			out, err := child(t, path, keyID, c.room, false)
			if strings.Contains(out, "CHILD-SKIP") {
				notTested(t, skipLine(out))
			}
			// CAP_IPC_LOCK sets the limit aside.
			if err != nil || !strings.Contains(out, c.want) {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
	t.Run("locked without room and without the check", func(t *testing.T) {
		if raceDetector {
			t.Skip(underRace)
		}
		out, err := child(t, path, keyID, "small", true)
		if strings.Contains(out, "CHILD-SKIP") {
			notTested(t, skipLine(out))
		}
		first, _, _ := strings.Cut(out[max(strings.Index(out, "fatal error"), 0):], "\n")
		t.Logf("without the check: %v: %s", err, first)
		if err == nil {
			t.Error("the process did not die: the check is not needed here")
		}
	})
}
