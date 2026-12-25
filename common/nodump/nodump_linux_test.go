package nodump_test

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"atoom.id/common/nodump"
)

const child = "NODUMP_CHILD"

// The process is closed to dumps for good, so the test binary runs it in a child, which is this binary again.
func TestProcess(t *testing.T) {
	if os.Getenv(child) != "" {
		if err := nodump.Process(); err != nil {
			t.Fatal(err)
		}
		var limit syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &limit); err != nil || limit.Cur != 0 || limit.Max != 0 {
			t.Fatalf("core limit %v %v", limit, err)
		}
		got, _, errno := syscall.Syscall(syscall.SYS_PRCTL, 3, 0, 0) // PR_GET_DUMPABLE
		if errno != 0 || got != 0 {
			t.Fatalf("dumpable %d %v", got, errno)
		}
		return
	}
	c := exec.Command(os.Args[0], "-test.run=^TestProcess$", "-test.v") //nolint:gosec // this binary
	c.Env = append(os.Environ(), child+"=1")
	out, err := c.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PASS: TestProcess") {
		t.Fatalf("%v\n%s", err, out)
	}
}
