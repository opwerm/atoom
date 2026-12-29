package receiver

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// The disk of the receiver. Its rules are those of the fs driver of the port (blob/fsdir, in Rust, which Go cannot link): a file is
// written to a temporary name in its own directory, synced, then linked to its name, which fails when the name exists, and the
// directories are synced. Files are 0640 and directories 0750, so that blob-fsreadonly can serve the same directory to another user
// of the group.

const (
	fileMode = 0o640
	dirMode  = 0o750
	// tmpPrefix starts a temporary file: no segment of a path starts with a dot, so no file of a caller has such a name.
	tmpPrefix = ".tmp-"
)

var (
	errTaken   = errors.New("taken")
	errDiffers = errors.New("differs")
	errPath    = errors.New("path")
)

// disk is the directory the receiver owns. Every operation goes through an [os.Root], so that no name leaves it.
type disk struct{ root *os.Root }

// openDisk opens dir, which must be a directory (not a symlink) of this process's user with a mode no wider than 0750.
func openDisk(dir string) (disk, error) {
	fi, err := os.Lstat(dir)
	switch {
	case err != nil:
		return disk{}, fmt.Errorf("the root: %w", err)
	case !fi.IsDir():
		return disk{}, errors.New("the root is not a directory (a symlink is refused)")
	case fi.Mode().Perm()&^dirMode != 0:
		return disk{}, fmt.Errorf("the root has mode %o, wider than %o", fi.Mode().Perm(), dirMode)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return disk{}, fmt.Errorf("the root is owned by uid %d, not by uid %d", st.Uid, os.Geteuid())
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return disk{}, fmt.Errorf("the root: %w", err)
	}
	return disk{root: r}, nil
}

// writeData writes the bytes of a new file. A variable for the tests, which make it fail as a full disk does.
var writeData = func(w io.Writer, data []byte) error {
	_, err := w.Write(data)
	return err
}

// create writes data at name, a path of the contract below the root, when nothing is there. When something is there it says whether
// it holds the same bytes (errTaken) or other bytes (errDiffers), and never changes it. When it returns nil or errTaken the file and
// its name are on the disk.
func (d disk) create(name string, data []byte) error {
	parts := strings.Split(name, "/")
	dirs := []string{"."}
	dir := ""
	for _, p := range parts[:len(parts)-1] {
		dir += p
		if err := d.mkdir(dir); err != nil {
			return err
		}
		dirs = append(dirs, dir)
		dir += "/"
	}

	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := dir + tmpPrefix + hex.EncodeToString(rnd[:])
	if err := d.write(tmp, data); err != nil {
		return err
	}
	// The temporary file is this call's own: removing it takes nothing from a caller.
	defer func() { _ = d.root.Remove(tmp) }()

	var found error
	switch err := d.root.Link(tmp, name); {
	case errors.Is(err, fs.ErrExist):
		if found = d.compare(name, data); !errors.Is(found, errTaken) {
			return found
		}
	case err != nil:
		return err
	}
	// Every directory up to the root: one of them may have been made by a call that has not synced it yet, or by one that a crash
	// ended before it did.
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := d.sync(dirs[i]); err != nil {
			return err
		}
	}
	return found
}

// chmodDir gives a new directory its mode, whatever the umask of the process made of it, and keeps the setgid bit it took from its parent
// (a Kubernetes volume with an fsGroup has it): a chmod without the bit clears it, and what is made below would lose the group that reads
// it.
func chmodDir(root *os.Root, name string) error {
	fi, err := root.Lstat(name)
	if err != nil {
		return err
	}
	setgid := fi.Mode() & os.ModeSetgid
	if fi.Mode().Perm() == dirMode {
		return nil
	}
	err = root.Chmod(name, dirMode|setgid)
	if setgid != 0 && errors.Is(err, fs.ErrPermission) {
		return root.Chmod(name, dirMode) // systemd's RestrictSUIDSGID= refuses a chmod that names the bit
	}
	return err
}

// mkdir makes the directory, or finds it there. Anything else under the name, a symlink too, is a path the store cannot hold.
func (d disk) mkdir(name string) error {
	err := d.root.Mkdir(name, dirMode)
	switch {
	case err == nil:
		return chmodDir(d.root, name)
	case !errors.Is(err, fs.ErrExist):
		return err
	}
	fi, err := d.root.Lstat(name)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errPath
	}
	return nil
}

// write makes a new file that holds data, synced.
func (d disk) write(name string, data []byte) (err error) {
	f, err := d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = d.root.Remove(name)
		}
	}()
	if err := f.Chmod(fileMode); err != nil {
		return err
	}
	if err := writeData(f, data); err != nil {
		return err
	}
	return f.Sync()
}

// compare says whether the file at name holds data: errTaken when it does, errDiffers when not. A file it finds the same is synced,
// so that "taken" means on the disk, also for a file that another program put there.
func (d disk) compare(name string, data []byte) error {
	fi, err := d.root.Lstat(name)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errPath
	}
	if fi.Size() != int64(len(data)) {
		return errDiffers
	}
	f, err := d.root.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	have, err := io.ReadAll(io.LimitReader(f, int64(len(data))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(have, data) {
		return errDiffers
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return errTaken
}

func (d disk) sync(name string) error {
	f, err := d.root.Open(name)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
