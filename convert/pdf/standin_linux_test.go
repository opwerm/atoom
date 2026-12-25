//go:build linux

package pdf_test

import (
	"bufio"
	"bytes"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/pdf"
	"atoom.id/convert/pdf/internal/pdftest"
)

type entry struct {
	path string
	mode fs.FileMode
	size int64
}

// tree is the directory and everything below it.
func tree(t *testing.T, dir string) (out []entry) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out = append(out, entry{rel, info.Mode(), info.Size()})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// misbehave is a file that makes the stand-in child do mode.
func misbehave(mode string) []byte { return []byte("%PDF-1.7 stand-in:" + mode + " ") }

// The outcomes of a child that does not do its work: each is a refusal of the right kind, and the driver works on.
func TestChildrenThatMisbehave(t *testing.T) {
	d := start(t, standInBin, func(o *pdf.Options) { o.Limits.WallMs, o.CPUTime = 4000, time.Second })
	for mode, want := range map[string]string{
		"spin":     convert.ReasonSlow, // the wall time
		"busy":     convert.ReasonSlow, // the CPU time
		"allocate": convert.ReasonKilled,
		"segfault": convert.ReasonKilled,
		"panic":    convert.ReasonKilled,
		"exit1":    convert.ReasonKilled,
		"half":     convert.ReasonKilled,
		"garbage":  convert.ReasonKilled,
		"outside":  convert.ReasonKilled,
		"setup":    convert.ReasonEngine,
	} {
		t.Run(mode, func(t *testing.T) {
			began := time.Now()
			d.refused(t, misbehave(mode), want)
			t.Logf("%s after %v", want, time.Since(began))
			d.answered(t, goodFile())
		})
	}
}

// A child that ends after it has sent the text of its pages, in any way, gives that text: the answer says that there may be more.
func TestAChildThatEndsAfterTheText(t *testing.T) {
	d := start(t, standInBin, func(o *pdf.Options) { o.Limits.WallMs, o.CPUTime = 4000, time.Second })
	for _, how := range []string{"trap", "memory", "panic", "segfault", "spin", "busy", "allocate", "half", "garbage", "cut", "exit1"} {
		t.Run(how, func(t *testing.T) {
			res := d.answered(t, misbehave("after-"+how))
			// The note arrived whole before the end.
			if got := pieces(res); got != "1:the page\na note" {
				t.Errorf("the answer is %q", got)
			}
			if e := res.GetExtent(); !e.GetTextUnread() || e.GetTextCut() || e.GetPagesRead() != 1 || e.GetPagesTotal() != 1 {
				t.Errorf("extent %v", e)
			}
			d.answered(t, goodFile())
		})
	}
}

// goodFile is a file that the stand-in reads as the real child does.
func goodFile() []byte { return pdftest.Text("a file the stand-in reads as the real child does") }

// A child that writes without end is killed at the output limit; what arrived is kept and marked.
func TestAChildThatWritesWithoutEnd(t *testing.T) {
	d := start(t, standInBin, nil)
	res := d.answered(t, misbehave("forever"))
	var total int
	for _, p := range res.GetPieces() {
		total += len(p.GetText())
	}
	if !res.GetExtent().GetTextCut() || total == 0 || total > 256<<10 {
		t.Errorf("%d bytes of text, extent %v", total, res.GetExtent())
	}
}

func TestTheChildHasNoEnvironment(t *testing.T) {
	t.Setenv("ATOOM_PDF_TEST_SECRET", "secret")
	d := start(t, standInBin, nil)
	if got := pieces(d.answered(t, misbehave("environment"))); got != "1:variables:0" {
		t.Errorf("the child says %q", got)
	}
}

// look runs the stand-in child that tries what a child that is taken over could try, against a UNIX socket that listens, a UDP
// port and a file of this test, and returns what worked.
func look(t *testing.T, d driver) string {
	t.Helper()
	// A UNIX socket path holds about 108 bytes: the directory is a short one.
	dir, err := os.MkdirTemp("/tmp", "atoom-pdf-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	data := misbehave("look " + listener.Addr().String() + " " + udp.LocalAddr().String() + " " + file)
	return strings.TrimPrefix(pieces(d.answered(t, data)), "1:")
}

// A confined child writes, reads, runs and starts nothing, and reaches neither the driver nor the network.
func TestAConfinedChild(t *testing.T) {
	d := start(t, standInBin, nil)
	if landlock, seccomp := d.Confinement(); !landlock || !seccomp {
		t.Skipf("this host gives Landlock %v, seccomp %v", landlock, seccomp)
	}
	if got := look(t, d); got != "looked" {
		t.Errorf("the child says %q", got)
	}
}

// On a host that lacks Landlock or seccomp the driver starts, reads files and says it once in its log; the other of the two
// holds what it can.
func TestAHostThatLacksAPart(t *testing.T) {
	for host, tc := range map[string]struct {
		landlock, seccomp bool
		can, cannot       []string
	}{
		// The filter alone: a file that is there can be read, and nothing else.
		"no-landlock": {false, true, []string{"read-a-file"}, []string{
			"made-a-file", "ran-a-program", "forked", "connected-to-a-socket", "sent-udp", "changed-a-mode", "could-signal-the-driver",
		}},
		// Landlock alone leaves processes, UNIX sockets, UDP, modes, shared memory and the calls of the message families.
		"no-seccomp": {true, false, []string{
			"forked", "left-the-group", "connected-to-a-socket", "sent-udp", "changed-a-mode", "shared-memory", "became-dumpable",
			"called-msgrcv", "called-mq_unlink",
		}, []string{"made-a-file", "read-a-file", "ran-a-program"}},
	} {
		t.Run(host, func(t *testing.T) {
			d := start(t, standInBin, func(o *pdf.Options) { o.Child = []string{standInBin, host} })
			if landlock, seccomp := d.Confinement(); landlock != tc.landlock || seccomp != tc.seccomp {
				t.Fatalf("the children say Landlock %v, seccomp %v", landlock, seccomp)
			}
			for part, has := range map[string]bool{"no Landlock": tc.landlock, "no seccomp": tc.seccomp} {
				if n := strings.Count(d.logs.String(), part); n != map[bool]int{true: 0, false: 1}[has] {
					t.Errorf("%d lines of %q in the log", n, part)
				}
			}
			got := strings.Fields(look(t, d))
			for _, what := range tc.can {
				if !slices.Contains(got, what) {
					t.Errorf("the child could not: %s (%q)", what, got)
				}
			}
			for _, what := range tc.cannot {
				if slices.Contains(got, what) {
					t.Errorf("the child could: %s (%q)", what, got)
				}
			}
		})
	}
}

// A child that cannot put up a wall that the driver's children had at start does not read the file.
func TestAChildThatLosesAWall(t *testing.T) {
	for _, host := range []string{"no-seccomp", "no-landlock"} {
		t.Run(host, func(t *testing.T) {
			lost := filepath.Join(t.TempDir(), "lost")
			d := start(t, standInBin, func(o *pdf.Options) { o.Child = []string{standInBin, "later", lost, host} })
			if landlock, seccomp := d.Confinement(); !landlock || !seccomp {
				t.Skipf("this host gives Landlock %v, seccomp %v", landlock, seccomp)
			}
			d.answered(t, goodFile())
			if err := os.WriteFile(lost, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			d.refused(t, goodFile(), convert.ReasonEngine)
			if !strings.Contains(d.logs.String(), "walls") {
				t.Errorf("the log does not say why: %s", d.logs)
			}
			if err := os.Remove(lost); err != nil {
				t.Fatal(err)
			}
			d.answered(t, goodFile())
		})
	}
}

// With neither Landlock nor seccomp the driver does not start, unless it is allowed to.
func TestAHostWithNeither(t *testing.T) {
	neither := func(o *pdf.Options) { o.Child = []string{standInBin, "neither"} }
	opts := pdf.Options{Child: []string{standInBin, "neither"}, Scratch: t.TempDir()}
	if d, err := pdf.New(t.Context(), opts); err == nil {
		_ = d.Close()
		t.Fatal("the driver started")
	} else if !strings.Contains(err.Error(), "allow-unconfined") {
		t.Errorf("the error does not say what to do: %v", err)
	}
	d := start(t, standInBin, func(o *pdf.Options) { neither(o); o.AllowUnconfined = true })
	d.answered(t, goodFile())
	for _, part := range []string{"no Landlock", "no seccomp"} {
		if n := strings.Count(d.logs.String(), part); n != 1 {
			t.Errorf("%d lines of %q in the log", n, part)
		}
	}
}

// A child that was ready and then says it could not be made ready is one that was killed: the engine is not blamed, and nothing
// it says on its standard error reaches the log.
func TestAChildThatLiesAboutItsSetup(t *testing.T) {
	d := start(t, standInBin, nil)
	d.refused(t, misbehave("lie"), convert.ReasonKilled)
	if strings.Contains(d.logs.String(), "secret") {
		t.Errorf("the log holds what the child said: %s", d.logs)
	}
	d.answered(t, goodFile())
}

// A child that has ended its answer and not yet exited is waited for: the driver does not kill it and then call it killed.
func TestAChildThatIsSlowToLeaveIsNotKilled(t *testing.T) {
	d := start(t, standInBin, nil)
	if got := pieces(d.answered(t, misbehave("linger"))); got != "1:lingered" {
		t.Errorf("the child says %q", got)
	}
}

// The child's process group is killed whole: a process it started does not live on, and does not hold up the answer.
func TestTheProcessGroupIsKilled(t *testing.T) {
	d := start(t, standInBin, nil)
	began := time.Now()
	res := d.answered(t, misbehave("family"))
	if time.Since(began) > 10*time.Second {
		t.Error("the answer waited for the process the child started")
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(pieces(res), "1:"))
	if err != nil {
		t.Fatalf("no process number in %q", pieces(res))
	}
	for range 100 {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if errors.Is(err, os.ErrNotExist) || strings.Contains(string(stat), ") Z ") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL) // the process this test's child started
	t.Error("the process the child started is alive")
}

// The data limit of a child bounds what it can take, whatever its memory is for: the stand-in allocates 16 MiB at a time under
// the child's limits and is stopped below memory_bytes.
func TestTheDataLimitBoundsAChild(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "file")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(misbehave("allocate")); err != nil {
		t.Fatal(err)
	}
	const limit = 400 << 20
	cmd := exec.Command(standInBin, "atoom-pdf-child", "--cache", t.TempDir(), "--data-memory", strconv.Itoa(limit), "--cpu", "15") //nolint:gosec // the built stand-in
	cmd.ExtraFiles = []*os.File{file}
	cmd.Env = []string{}
	var said bytes.Buffer
	cmd.Stderr = &said
	err = cmd.Run()
	if err == nil {
		t.Fatal("the child took 64 GiB")
	}
	taken := 0
	for lines := bufio.NewScanner(&said); lines.Scan(); {
		if n, err := strconv.Atoi(lines.Text()); err == nil {
			taken = n
		}
	}
	t.Logf("stopped after %d MiB under a limit of %d MiB: %v", taken, limit>>20, err)
	if taken < 100 || taken >= limit>>20 {
		t.Errorf("taken %d MiB", taken)
	}
}

// A driver whose engine stops working is sick, and every file is engine until the self-test passes again.
func TestASickDriver(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "child")
	install := func(script string) {
		t.Helper()
		if err := os.WriteFile(program+".new", []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // a script of this test, which must run
			t.Fatal(err)
		}
		if err := os.Rename(program+".new", program); err != nil {
			t.Fatal(err)
		}
	}
	install("exec " + standInBin + ` "$@"`)
	d := start(t, program, nil)
	d.answered(t, goodFile())
	install("exit 2")
	// The child dies for no reason and so does the self-test: not the file's fault.
	d.refused(t, goodFile(), convert.ReasonEngine)
	d.refused(t, goodFile(), convert.ReasonEngine)
	install("exec " + standInBin + ` "$@"`)
	d.answered(t, goodFile())
}
