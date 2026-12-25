//go:build linux

package pdf

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// prepareTime is the longest the compiling of PDFium may take.
const prepareTime = 5 * time.Minute

// rootPrefix starts the name of a driver's directory below the scratch.
const rootPrefix = "atoom-convert-pdf-"

// engineDir is one compiled PDFium, in a directory of its own. It is never written again: a driver that needs a new one makes it
// beside the old one and takes it in its place.
type engineDir struct {
	root, cache string
	// lock is root, open and locked for as long as the directory is in use: a driver that starts removes the unlocked ones.
	lock *os.File
	// users and retired are guarded by Driver.mu.
	users   int
	retired bool
}

// build compiles PDFium, in a process of its own, into a new directory below the scratch, and makes it read-only.
func (d *Driver) build(ctx context.Context) (e *engineDir, err error) {
	if err := os.MkdirAll(d.opts.Scratch, 0o700); err != nil {
		return nil, fmt.Errorf("pdf: the scratch: %w", err)
	}
	// A new name of mode 0700 each time: nobody else can have made it before.
	root, err := os.MkdirTemp(d.opts.Scratch, rootPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("pdf: the scratch: %w", err)
	}
	e = &engineDir{root: root, cache: filepath.Join(root, "cache")}
	defer func() {
		if err != nil {
			e.remove()
		}
	}()
	if e.lock, err = lockDir(root); err != nil {
		return e, fmt.Errorf("pdf: the scratch: %w", err)
	}
	// Made after the lock: the sweep takes only a directory that has it (see sweep).
	if err := os.Mkdir(e.cache, 0o700); err != nil {
		return e, fmt.Errorf("pdf: the cache: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, prepareTime)
	defer cancel()
	if err := d.command(cctx, prepareArg, e.cache).Run(); err != nil {
		return e, fmt.Errorf("pdf: PDFium cannot be compiled: %w", err)
	}
	return e, writable(e.cache, false)
}

// lockDir opens a directory, not through a link, and locks it. It fails when another holds the lock.
func lockDir(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0) //nolint:gosec // below the scratch
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// ownDir reports whether path is a directory, not a link, of this user that no other user can enter.
func ownDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// intact reports whether the directory is still as build left it: a cleaner of temporary files may have taken it or its mode.
func (e *engineDir) intact() bool {
	for _, p := range []string{e.root, e.cache} {
		info, err := os.Lstat(p)
		if err != nil || !ownDir(p) || info.Mode().Perm()&0o500 != 0o500 {
			return false
		}
	}
	return true
}

// remove removes the directory and gives up its lock.
func (e *engineDir) remove() {
	_ = writable(e.root, true)
	_ = os.RemoveAll(e.root)
	if e.lock != nil {
		_ = e.lock.Close()
	}
}

// writable gives or takes the owner's right to write below dir.
func writable(dir string, on bool) error {
	return filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := os.FileMode(0o400)
		if e.IsDir() {
			mode = 0o500
		}
		if on {
			mode |= 0o200
		}
		return os.Chmod(path, mode) //nolint:gosec // the driver's own directory
	})
}

// sweep removes the directories that drivers left which were killed: those of this user below the scratch that no driver holds a
// lock on. The directory of a running driver is locked, and one that is being made has no cache yet.
func sweep(scratch string) {
	entries, err := os.ReadDir(scratch)
	if err != nil {
		return
	}
	for _, entry := range entries {
		root := filepath.Join(scratch, entry.Name())
		if !strings.HasPrefix(entry.Name(), rootPrefix) || !ownDir(root) {
			continue
		}
		lock, err := lockDir(root)
		if err != nil {
			continue
		}
		e := &engineDir{root: root, cache: filepath.Join(root, "cache"), lock: lock}
		if !ownDir(e.cache) {
			_ = lock.Close()
			continue
		}
		e.remove()
	}
}

// use is the directory to start a child with. The caller gives it back with done.
func (d *Driver) use() *engineDir {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dir.users++
	return d.dir
}

// done gives back what use gave; a directory that was replaced goes away with its last child.
func (d *Driver) done(e *engineDir) {
	d.mu.Lock()
	e.users--
	gone := e.retired && e.users == 0
	d.mu.Unlock()
	if gone {
		e.remove()
	}
}

// swap takes e in the place of the directory in use.
func (d *Driver) swap(e *engineDir) {
	d.mu.Lock()
	old := d.dir
	d.dir = e
	old.retired = true
	gone := old.users == 0
	d.mu.Unlock()
	if gone {
		old.remove()
	}
}
