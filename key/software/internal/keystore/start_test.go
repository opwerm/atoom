package keystore_test

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/key/purpose"
	"atoom.id/key/software/internal/keystore"
)

const (
	startDir   = "ATOOM_KEYSTORE_START_DIR"
	startUmask = "ATOOM_KEYSTORE_START_UMASK"
	startRoot  = "ATOOM_KEYSTORE_START_ROOT"
)

// manySet is a declaration of many signing purposes and one ROOT purpose.
func manySet() *purpose.Set {
	var d []purpose.Declaration
	for i := range 12 {
		algorithm := purpose.ES384
		if i%2 == 1 {
			algorithm = purpose.ES256
		}
		d = append(d, purpose.Declaration{Name: "p" + strconv.Itoa(i), Algorithm: algorithm, Operations: []purpose.Operation{purpose.Sign}})
	}
	d = append(d, purpose.Declaration{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}})
	return purpose.MustNew(d)
}

// TestStartChild is one of the processes of the tests below. It says that it is ready, waits until its input is closed, opens the state
// directory and has every key made, and prints what it got.
func TestStartChild(t *testing.T) {
	dir := os.Getenv(startDir)
	if dir == "" {
		t.Skip("a child of the tests of two starts")
	}
	if mask := os.Getenv(startUmask); mask != "" {
		n, err := strconv.ParseInt(mask, 8, 32)
		if err != nil {
			t.Fatal(err)
		}
		syscall.Umask(int(n))
	}
	fmt.Println("READY")
	_, _ = io.Copy(io.Discard, os.Stdin)
	set := manySet()
	if os.Getenv(startRoot) != "" {
		version, err := keystore.AddRootVersion(dir, set, "root", nil)
		if err != nil {
			t.Fatal("AddRootVersion: ", err)
		}
		fmt.Println("ROOT", version)
	}
	s, err := keystore.Open(dir, set, nil)
	if err != nil {
		t.Fatal("Open: ", err)
	}
	for _, d := range set.List() {
		if d.Algorithm == purpose.ROOT {
			continue
		}
		spki, _, err := s.Ensure(d.Name, d.Algorithm)
		if err != nil {
			t.Fatal("Ensure: ", err)
		}
		fmt.Println("KEY", d.Name, hex.EncodeToString(spki))
	}
}

// startTwo runs two processes on one state directory, released at the same moment, and returns what each got: its keys by purpose, and
// the version of the root that it made.
func startTwo(t *testing.T, dir string, env ...string) (keys [2]map[string]string, versions [2]string) {
	t.Helper()
	var cmds [2]*exec.Cmd
	var inputs [2]io.WriteCloser
	var outputs [2]*bufio.Reader
	for i := range cmds {
		cmd := exec.Command(os.Args[0], "-test.run=^TestStartChild$") //nolint:gosec // this test binary
		cmd.Env = append(append(os.Environ(), startDir+"="+dir), env...)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds[i], inputs[i], outputs[i] = cmd, in, bufio.NewReader(out)
	}
	for i := range cmds {
		if line, err := outputs[i].ReadString('\n'); err != nil || line != "READY\n" {
			t.Fatalf("a child is not ready: %q %v", line, err)
		}
	}
	for i := range cmds {
		_ = inputs[i].Close()
	}
	for i := range cmds {
		out, err := io.ReadAll(outputs[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := cmds[i].Wait(); err != nil {
			t.Errorf("a process did not start: %v\n%s", err, out)
		}
		keys[i] = map[string]string{}
		for line := range strings.Lines(string(out)) {
			switch f := strings.Fields(line); {
			case len(f) == 3 && f[0] == "KEY":
				keys[i][f[1]] = f[2]
			case len(f) == 2 && f[0] == "ROOT":
				versions[i] = f[1]
			}
		}
	}
	return keys, versions
}

func twoStarts(t *testing.T, rounds int, env ...string) {
	t.Helper()
	for round := range rounds {
		dir := filepath.Join(t.TempDir(), "state")
		if round%2 == 1 { // an empty directory that is there; the other rounds have none
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		keys, _ := startTwo(t, dir, env...)
		if t.Failed() {
			t.Fatalf("round %d", round)
		}
		if len(keys[0]) != 12 || !maps.Equal(keys[0], keys[1]) {
			t.Fatalf("round %d: the processes do not have the same keys: %d and %d", round, len(keys[0]), len(keys[1]))
		}
	}
}

func TestTwoProcessesStartOnOneEmptyDirectory(t *testing.T) { twoStarts(t, 30) }

// A umask that takes bits of the owner: the new directory has its mode only after the Chmod of its maker.
func TestTwoProcessesStartWithANarrowingUmask(t *testing.T) { twoStarts(t, 30, startUmask+"=0777") }

// Two that add a version of the root at once, on an absent directory, and open it: both succeed, with one version each.
func TestTwoProcessesMakeARootKeySet(t *testing.T) {
	for round := range 15 {
		dir := filepath.Join(t.TempDir(), "state")
		keys, versions := startTwo(t, dir, startRoot+"=1")
		got := versions[:]
		slices.Sort(got)
		if t.Failed() || !slices.Equal(got, []string{"1", "2"}) || !maps.Equal(keys[0], keys[1]) {
			t.Fatalf("round %d: versions %v", round, got)
		}
	}
}

func temporary(t *testing.T, dir, name string, modified time.Time) string {
	t.Helper()
	path := filepath.Join(dir, ".tmp-"+name)
	if err := os.WriteFile(path, []byte("half a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return path
}

// A temporary file that is young may be one that another process is writing; one that is dated in the future, after a clock was set
// back, has no known age.
func TestOnlyAnOldTemporaryFileIsRemoved(t *testing.T) {
	dir := stateDir(t)
	now := time.Now()
	fresh := temporary(t, dir, "fresh", now)
	young := temporary(t, dir, "young", now.Add(-30*time.Second))
	future := temporary(t, dir, "future", now.Add(time.Hour))
	old := temporary(t, dir, "old", now.Add(-2*time.Minute))
	if _, err := keystore.Open(dir, refSet, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fresh, young, future} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("removed: %s", filepath.Base(path))
		}
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the old temporary file is still there")
	}
}

// The maker of a directory gives it its mode a moment after it made it; a directory that stays without its mode is refused.
func TestADirectoryThatIsBeingMade(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		time.Sleep(200 * time.Millisecond)
		done <- os.Chmod(dir, 0o700) //nolint:gosec // the mode the driver demands
	}()
	_, err := keystore.Open(dir, refSet, nil)
	if chmod := <-done; chmod != nil {
		t.Fatal(chmod)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // the refused mode
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }() //nolint:gosec // so that the test directory can be removed
	_, err = keystore.Open(dir, refSet, nil)
	if p := problems(t, err); len(p) != 1 || !strings.Contains(p[0], "mode 0500") {
		t.Fatal(p)
	}
}
