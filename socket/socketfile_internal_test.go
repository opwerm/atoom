package socket

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A real later socket at the same path, after the old listener is closed and its file gone: on ext4 it has the number of the old one,
// and the old server's removal is still not to touch it. The log says which of the two this file system showed.
func TestTheOldRemovalLeavesALaterSocketAtThePath(t *testing.T) {
	dir, err := os.MkdirTemp("", "n")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	old, oldFile, err := listen(path, 0o600, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = old.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // past the step of the file system's clock
	next, nextFile, err := listen(path, 0o600, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	t.Logf("the later socket has the number of the old one: %v", os.SameFile(oldFile.made, nextFile.made))
	oldFile.remove()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the later socket was removed: %v", err)
	}
	nextFile.remove()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("its own server did not remove it: %v", err)
	}
}
