//go:build linux

package pdf

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A driver that makes its directory waits for the lock, which the sweep of another driver can hold for a moment.
func TestTheLockOfANewDirectoryIsWaitedFor(t *testing.T) {
	dir := t.TempDir()
	held, err := lockDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := lockDir(dir, false); err == nil {
		_ = other.Close()
		t.Fatal("two hold the lock")
	}
	done := make(chan error, 1)
	go func() {
		f, err := lockDir(dir, true)
		if err == nil {
			err = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the lock was given up and not taken")
	}
}

// A link below a driver's directory does not lead the change of modes outside it.
func TestWritableLeavesLinksAlone(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{false, true} {
		if err := writable(dir, on); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(outside)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("the file the link names has mode %o", mode)
		}
	}
}
