package lockedfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// step is called before each step of placeFile; an error of it is the failure of that step. A seam of the tests.
var step = func(string) error { return nil }

// placeFile writes data to a new file at path: a temporary file in the same directory, mode 0600 and synced, a hard link to the name,
// which never replaces a file, the removal of the temporary file and a sync of the directory. The directory is resolved once, as the
// system resolves it (a "link/.." is not cleaned away), and every step is relative to it. An error that wraps ErrNotSynced means that
// the file is in place and whole; after any other error it is not there, except when the link reported an error and the name could not
// be looked at, which the error says. No error names a path.
func placeFile(path string, data []byte) error {
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return bare(err)
	}
	defer func() { _ = root.Close() }()
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return bare(err)
	}
	tmp := ".tmp-" + hex.EncodeToString(rnd[:])
	if err := step("create"); err != nil {
		return bare(err)
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return bare(err)
	}
	defer func() {
		_ = f.Close()
		_ = root.Remove(tmp)
	}()
	if err := writeSynced(f, data); err != nil {
		return bare(err)
	}
	if err := link(root, tmp, name); err != nil {
		// A file system can make the link and still report an error (a network file system that sends a request twice): the name says
		// which it was.
		switch linked, lookErr := isTheFile(root, tmp, name); {
		case errors.Is(lookErr, errTaken):
			return linkError(fs.ErrExist)
		case lookErr != nil:
			return fmt.Errorf("lockedfile: the hard link reported an error and the name cannot be looked at: the file may be there: %w", bare(lookErr))
		case !linked:
			return linkError(err)
		}
	}
	// Before the sync of the directory, so that it covers the removal too. A temporary file that stays holds ciphertext only.
	if step("remove") == nil {
		_ = root.Remove(tmp)
	}
	if err := syncDir(root); err != nil {
		return fmt.Errorf("%w: %w", ErrNotSynced, bare(err))
	}
	return nil
}

func writeSynced(f *os.File, data []byte) error {
	if err := step("write"); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil { // the umask may have narrowed it
		return err
	}
	if err := step("sync"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

func syncDir(root *os.Root) error {
	if err := step("syncdir"); err != nil {
		return err
	}
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func link(root *os.Root, tmp, name string) error {
	if err := step("link"); err != nil {
		return err
	}
	if err := root.Link(tmp, name); err != nil {
		return err
	}
	return step("linked") // a link that worked and reported an error
}

var errTaken = errors.New("lockedfile: another file has the name")

// isTheFile says whether name is the temporary file, that is, whether the link to it was made. A name that another file has is
// errTaken, whatever the link reported.
func isTheFile(root *os.Root, tmp, name string) (bool, error) {
	if err := step("look"); err != nil {
		return false, err
	}
	placed, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	own, err := root.Lstat(tmp)
	if err != nil {
		return false, err
	}
	if !os.SameFile(own, placed) {
		return false, errTaken
	}
	return true, nil
}

// linkError is the error of the hard link: fs.ErrExist for a taken name. A file system without hard links answers here.
func linkError(err error) error {
	var le *os.LinkError
	if errors.As(err, &le) {
		err = le.Err
	}
	return fmt.Errorf("lockedfile: the hard link to the name failed: %w", err)
}
