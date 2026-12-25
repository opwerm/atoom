//go:build linux

package pdf_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/pdf"
)

// roots are the drivers' directories below the scratch.
func roots(t *testing.T, scratch string) []string {
	t.Helper()
	out, err := filepath.Glob(filepath.Join(scratch, "atoom-convert-pdf-*"))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// thaw lets the test remove what a driver made read-only.
func thaw(dir string) {
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			_ = os.Chmod(path, 0o700) //nolint:gosec // the test's own directory
		}
		return nil
	})
}

// On a scratch that does not keep modes the driver does not start, and leaves nothing there.
func TestAScratchThatKeepsNoModes(t *testing.T) {
	scratch := t.TempDir()
	d, err := pdf.New(t.Context(), pdf.Options{Child: []string{standInBin, "loose"}, Scratch: scratch})
	if err == nil {
		_ = d.Close()
		t.Fatal("the driver started")
	}
	if !strings.Contains(err.Error(), "modes") {
		t.Errorf("the error does not say what is wrong: %v", err)
	}
	if left := roots(t, scratch); len(left) != 0 {
		t.Errorf("left in the scratch: %q", left)
	}
}

// While one call brings the engine back, the others are told at once that it cannot work: they do not wait for it.
func TestNobodyWaitsForTheRecovery(t *testing.T) {
	scratch := t.TempDir()
	t.Cleanup(func() { thaw(scratch) })
	slow := filepath.Join(t.TempDir(), "slow")
	d := start(t, standInBin, func(o *pdf.Options) {
		o.Scratch, o.Child = scratch, []string{standInBin, "slow", slow}
	})
	if err := os.WriteFile(slow, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, r := range roots(t, scratch) {
		thaw(r)
		if err := os.RemoveAll(r); err != nil {
			t.Fatal(err)
		}
	}
	first := make(chan error, 1)
	go func() {
		_, err := d.convert(t, goodFile())
		first <- err
	}()
	// The new directory is there: the recovery is at work.
	for began := time.Now(); len(roots(t, scratch)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > 30*time.Second {
			t.Fatal("no new directory")
		}
	}
	began := time.Now()
	d.refused(t, goodFile(), convert.ReasonEngine)
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("a call waited %v for the recovery of another", took)
	}
	if err := <-first; err != nil {
		t.Errorf("the call that brought the engine back: %v", err)
	}
	d.answered(t, goodFile())
}

// A driver that starts removes what a killed one left, and nothing of one that runs.
func TestWhatAKilledDriverLeft(t *testing.T) {
	scratch := t.TempDir()
	t.Cleanup(func() { thaw(scratch) })
	// A UNIX socket path holds about 108 bytes: the directory is a short one.
	dir, err := os.MkdirTemp("/tmp", "atoom-pdf-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	cmd := exec.Command(driverBin, "serve", "--socket", socket, "--scratch", scratch) //nolint:gosec // the built driver
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Since(start) > time.Minute {
			_ = cmd.Process.Kill()
			t.Fatal("the socket did not appear")
		}
	}
	left := roots(t, scratch)

	running := start(t, driverBin, func(o *pdf.Options) { o.Scratch = scratch })
	if n := len(roots(t, scratch)); len(left) != 1 || n != 2 {
		t.Errorf("%d directories of the first driver, then %d of two that run", len(left), n)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	next := start(t, driverBin, func(o *pdf.Options) { o.Scratch = scratch })
	now := roots(t, scratch)
	if len(now) != 2 || slices.Contains(now, left[0]) {
		t.Errorf("after a driver was killed and another started: %q (the killed one's: %q)", now, left)
	}
	running.answered(t, goodFile())
	next.answered(t, goodFile())
}

// A cleaner of the temporary directory takes the compiled PDFium away, or changes its mode: the next file is read all the same.
func TestTheScratchIsLost(t *testing.T) {
	for name, lose := range map[string]func(t *testing.T, scratch string){
		"the driver's directory": func(t *testing.T, scratch string) {
			for _, r := range roots(t, scratch) {
				thaw(r)
				if err := os.RemoveAll(r); err != nil {
					t.Fatal(err)
				}
			}
		},
		"the whole scratch": func(t *testing.T, scratch string) {
			thaw(scratch)
			if err := os.RemoveAll(scratch); err != nil {
				t.Fatal(err)
			}
		},
		"the mode of the driver's directory": func(t *testing.T, scratch string) {
			for _, r := range roots(t, scratch) {
				if err := os.Chmod(r, 0); err != nil {
					t.Fatal(err)
				}
			}
		},
		"the compiled files": func(t *testing.T, scratch string) {
			for _, r := range roots(t, scratch) {
				thaw(r)
				if err := os.RemoveAll(filepath.Join(r, "cache")); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			scratch := filepath.Join(t.TempDir(), "scratch")
			if err := os.Mkdir(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			d := start(t, driverBin, func(o *pdf.Options) { o.Scratch = scratch })
			t.Cleanup(func() { thaw(scratch) })
			d.answered(t, goodFile())
			lose(t, scratch)
			d.answered(t, goodFile())
			if n := len(roots(t, scratch)); n != 1 {
				t.Errorf("%d directories of the driver", n)
			}
		})
	}
}
