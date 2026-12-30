// Package fs is the local directory driver of the large file port, atoom.largefile.v1alpha1. The Go module is atoom.id/largefile/fs.
// A Go program mounts its handler in its own process ([Driver.Handler]); the program cmd/fs serves it on a UNIX socket.
//
//   - A file is written under a temporary name that starts with a dot, in the directory of its name, synced, and linked to its
//     name, which fails when the name is taken: of any number of writers exactly one wins, and nothing is replaced. The
//     directories are synced before the answer.
//   - No path of a caller starts a segment with a dot, so no caller reads, lists or takes a temporary file. A process that dies in
//     a write can leave one; nothing removes it.
//   - An upload in pieces goes on after a break (pieces.go). One that is not finished stays until [Driver.Abort] or [Driver.Sweep].
//   - Every path is opened through an [os.Root] of the directory, so that no name leaves it, and a symlink is served as nothing.
//   - Nothing is deleted, unless a host mounts [Driver.DeleteHandler] too. A delete removes the name of one regular file and syncs
//     its directory. It follows no symlink, and removes no directory and no temporary file.
//
// Linux is where it is released and tried. A file that its host did not write (another program in the directory) is served as it
// is.
package fs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"

	"atoom.id/largefile"
)

const (
	// Files are 0640 and directories 0750, so that another user of the group can read the store.
	fileMode = 0o640
	dirMode  = 0o750
	// tmpPrefix starts a temporary file.
	tmpPrefix = ".tmp-"
	// DefaultMaxFileBytes is the largest file when [Options.MaxFileBytes] is 0: that of one Create of the S3 driver, so that a file
	// one takes the other takes too.
	DefaultMaxFileBytes = 5 << 30
)

// Options are what the driver needs.
type Options struct {
	// Root is the directory the files are kept in: of this process's user, with a mode no wider than 0750. Required.
	Root string
	// MaxFileBytes is the largest file of one Create; 0 is [DefaultMaxFileBytes].
	MaxFileBytes int64
	// MaxUploadBytes is the largest file in pieces; 0 is MaxFileBytes when that is set, else [DefaultMaxUploadBytes].
	MaxUploadBytes int64
	// Limits bound the waits for a caller.
	Limits largefile.Limits
	// Logger receives the lines of the driver; nil means slog.Default().
	Logger *slog.Logger
}

// Driver is the store over one directory.
type Driver struct {
	root *os.Root
	o    Options
	// at is called at each step of an upload in pieces; only a test sets it, to end the process there.
	at func(step string)
}

var (
	_ largefile.Backend = (*Driver)(nil)
	_ largefile.Deleter = (*Driver)(nil)
)

// New checks the options and opens the directory.
func New(o Options) (*Driver, error) {
	if o.Root == "" || o.MaxFileBytes < 0 || o.MaxUploadBytes < 0 {
		return nil, errors.New("fs: a root is required, and the largest file is not negative")
	}
	// A host that bounded its files and says nothing of uploads in pieces bounds both.
	if o.MaxUploadBytes == 0 {
		o.MaxUploadBytes = o.MaxFileBytes
	}
	if o.MaxUploadBytes == 0 {
		o.MaxUploadBytes = DefaultMaxUploadBytes
	}
	if o.MaxFileBytes == 0 {
		o.MaxFileBytes = DefaultMaxFileBytes
	}
	fi, err := os.Lstat(o.Root)
	switch {
	case err != nil:
		return nil, fmt.Errorf("fs: the root: %w", err)
	case !fi.IsDir():
		return nil, errors.New("fs: the root is not a directory (a symlink is refused)")
	case fi.Mode().Perm()&^dirMode != 0:
		return nil, fmt.Errorf("fs: the root has mode %o, wider than %o", fi.Mode().Perm(), dirMode)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("fs: the root is owned by uid %d, not by uid %d", st.Uid, os.Geteuid())
	}
	r, err := os.OpenRoot(o.Root)
	if err != nil {
		return nil, fmt.Errorf("fs: the root: %w", err)
	}
	return &Driver{root: r, o: o}, nil
}

// Close closes the directory.
func (d *Driver) Close() error { return d.root.Close() }

// Handler returns the path and the handler of the port, to mount on a server or an in-memory transport.
func (d *Driver) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return largefile.NewHandler(d, largefile.Options{Limits: d.o.Limits, Logger: d.o.Logger}, opts...)
}

// DeleteHandler returns the path and the handler of the delete service, for a host that wants files to be deleted: it mounts it
// beside [Driver.Handler], or on a server of its own. Without this call nothing is deleted.
func (d *Driver) DeleteHandler(opts ...connect.HandlerOption) (string, http.Handler) {
	return largefile.NewDeleteHandler(d, largefile.Options{Logger: d.o.Logger}, opts...)
}

// MaxFileBytes is the largest file of one Create.
func (d *Driver) MaxFileBytes() int64 { return d.o.MaxFileBytes }

// linked is a file that has a second name on the disk: a temporary name that a write left behind when its process died, or a link
// that another program made. Removing one name would leave the bytes, so neither is removed.
type linked struct{}

func (linked) Error() string      { return "fs: the file has a second name on the disk" }
func (l linked) LogCause() string { return l.Error() + ", so it is not deleted: remove the other name" }

// parent opens the directory of name from the root, one segment at a time, and follows no symlink: nil when one of the segments is
// not there, or is not a directory.
func (d *Driver) parent(name string) (*os.File, error) {
	dir, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	segments := strings.Split(name, "/")
	for _, s := range segments[:len(segments)-1] {
		fd, err := unix.Openat(int(dir.Fd()), s, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = dir.Close()
		switch {
		case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP):
			return nil, nil
		case err != nil:
			return nil, err
		}
		dir = os.NewFile(uintptr(fd), "parent")
	}
	return dir, nil
}

// Delete removes the name of a file and syncs its directory. Only a regular file is removed: for a name that holds nothing, a
// directory or a symlink, and for a name below a symlink, there is no file, and nothing is touched ([largefile.ErrAbsent]). The
// directories stay, also the empty ones. A download that is open goes on to its end, and the disk takes the space back after it.
func (d *Driver) Delete(ctx context.Context, name string) (err error) {
	if !largefile.ValidPath(name) {
		return largefile.ErrPath // no temporary name is a path, and no name that leaves the root
	}
	dir, err := d.parent(name)
	if err != nil {
		return err
	}
	if dir == nil {
		return d.missing()
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	base := name[strings.LastIndexByte(name, '/')+1:]
	// The name is not there. A call before this one may have removed it and ended before its sync.
	gone := func() error {
		if err := dir.Sync(); err != nil {
			return err
		}
		return d.missing()
	}
	var st unix.Stat_t
	switch err := unix.Fstatat(int(dir.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return gone()
	case err != nil:
		return err
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return d.missing()
	case st.Nlink > 1:
		// The second name may be that of the upload that made the file: it is removed, and any other keeps the file.
		if err := removeUploadNames(dir, st); err != nil {
			return err
		}
		d.step("delete: looked for the upload's name")
		switch err := unix.Fstatat(int(dir.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); {
		case errors.Is(err, unix.ENOENT):
			return gone() // another delete came first
		case err != nil:
			return err
		}
		if st.Nlink > 1 {
			return linked{}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Unlinkat with no flags removes no directory, also when one took the place of the file since.
	if err := unix.Unlinkat(int(dir.Fd()), base, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return dir.Sync()
}

// parents says whether every directory above name is a directory, and not a symlink or a file: false when one is not there or is
// something else.
func (d *Driver) parents(name string) (bool, error) {
	for i := range len(name) {
		if name[i] != '/' {
			continue
		}
		fi, err := d.root.Lstat(name[:i])
		switch {
		case errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return false, nil
		case err != nil:
			return false, err
		case !fi.IsDir():
			return false, nil
		}
	}
	return true, nil
}

// regular is the file at name, or [largefile.ErrAbsent] when there is no regular file there.
func (d *Driver) regular(name string) (iofs.FileInfo, error) {
	ok, err := d.parents(name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, d.missing()
	}
	fi, err := d.root.Lstat(name)
	switch {
	case errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return nil, d.missing()
	case err != nil:
		return nil, err
	case !fi.Mode().IsRegular():
		return nil, largefile.ErrAbsent
	}
	return fi, nil
}

// missing is the error for a name that is not there: a root that is gone, as of a disk that is not mounted, must not read as an
// empty store.
func (d *Driver) missing() error {
	if _, err := os.Stat(d.o.Root); err != nil {
		return err
	}
	return largefile.ErrAbsent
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
	if setgid != 0 && errors.Is(err, iofs.ErrPermission) {
		return root.Chmod(name, dirMode) // systemd's RestrictSUIDSGID= refuses a chmod that names the bit
	}
	return err
}

// mkdirs makes the directories above name and returns them with the root, from the top.
func (d *Driver) mkdirs(name string) ([]string, error) {
	dirs := []string{"."}
	for i := range len(name) {
		if name[i] != '/' {
			continue
		}
		dir := name[:i]
		err := d.root.Mkdir(dir, dirMode)
		switch {
		case err == nil:
			if err := chmodDir(d.root, dir); err != nil {
				return nil, err
			}
		case errors.Is(err, iofs.ErrExist):
			fi, err := d.root.Lstat(dir)
			if err != nil {
				return nil, err
			}
			if !fi.IsDir() {
				return nil, largefile.ErrPath
			}
		default:
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

// syncDirs syncs every directory up to the root: one of them may have been made by a call that has not synced it yet, or by one
// that a crash ended before it did.
func (d *Driver) syncDirs(dirs []string) error {
	for i := len(dirs) - 1; i >= 0; i-- {
		f, err := d.root.Open(dirs[i])
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	d.step("sync: the directories")
	return nil
}

// Create writes a file when the name is free.
func (d *Driver) Create(ctx context.Context, f largefile.File, body io.Reader) (err error) {
	dirs, err := d.mkdirs(f.Path)
	if err != nil {
		return err
	}
	// A name that is taken is said before the bytes are taken. The link below decides.
	switch fi, err := d.root.Lstat(f.Path); {
	case err == nil && fi.IsDir():
		return largefile.ErrPath // other files are below this name
	case err == nil:
		return d.taken(dirs)
	case !errors.Is(err, iofs.ErrNotExist):
		return err
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	dir := f.Path[:strings.LastIndexByte(f.Path, '/')+1]
	tmp := dir + tmpPrefix + hex.EncodeToString(rnd[:])
	out, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	// The temporary file is this call's own: removing it takes nothing from a caller.
	removed := false
	defer func() {
		_ = out.Close()
		if !removed {
			_ = d.root.Remove(tmp)
		}
	}()
	if err := out.Chmod(fileMode); err != nil {
		return err
	}
	if _, err := io.CopyBuffer(struct{ io.Writer }{out}, body, make([]byte, largefile.ChunkBytes)); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	// A call that was ended has no one to tell of the file.
	if err := ctx.Err(); err != nil {
		return err
	}
	switch err := d.root.Link(tmp, f.Path); {
	case errors.Is(err, iofs.ErrExist):
		return d.taken(dirs)
	case err != nil:
		return err
	}
	removed = d.root.Remove(tmp) == nil
	return d.syncDirs(dirs)
}

// taken answers [largefile.ErrTaken] for a name that is on the disk: a sender counts it as there.
func (d *Driver) taken(dirs []string) error {
	if err := d.syncDirs(dirs); err != nil {
		return err
	}
	return largefile.ErrTaken
}

// part is a range of an open file.
type part struct {
	io.Reader
	io.Closer
}

// Open reads a file from offset.
func (d *Driver) Open(_ context.Context, name string, offset, length int64) (io.ReadCloser, int64, error) {
	if _, err := d.regular(name); err != nil {
		return nil, 0, err
	}
	f, err := d.root.Open(name)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, 0, largefile.ErrAbsent
	}
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err == nil {
		_, err = f.Seek(min(offset, fi.Size()), io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	var r io.Reader = f
	if length > 0 {
		r = io.LimitReader(f, length)
	}
	return part{r, f}, fi.Size(), nil
}

// Stat says what the directory knows of a file. It keeps no hash.
func (d *Driver) Stat(_ context.Context, name string) (largefile.Info, error) {
	fi, err := d.regular(name)
	if err != nil {
		return largefile.Info{}, err
	}
	return largefile.Info{Path: name, Size: fi.Size(), Time: fi.ModTime()}, nil
}

// List answers one page of the files under a prefix, in byte order. The page token is the last path of the page before.
func (d *Driver) List(ctx context.Context, prefix, token string, size int) ([]largefile.Info, string, error) {
	if token != "" && !largefile.ValidPath(token) {
		return nil, "", largefile.ErrPath
	}
	if _, err := os.Stat(d.o.Root); err != nil {
		return nil, "", err
	}
	w := walk{d: d, ctx: ctx, prefix: prefix, after: token, want: size + 1}
	if err := w.dir(""); err != nil {
		return nil, "", err
	}
	if len(w.found) <= size {
		return w.found, "", nil
	}
	w.found = w.found[:size]
	return w.found, w.found[size-1].Path, nil
}

// walk collects a page of files in byte order of the whole path.
type walk struct {
	d             *Driver
	ctx           context.Context
	prefix, after string
	want          int
	found         []largefile.Info
}

// dir walks the directory rel, "" for the root, else ending in "/". The names of a level are sorted with a "/" after a
// directory's, so that the order is that of the whole paths: "a-b" is before "a/b".
func (w *walk) dir(rel string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	name := strings.TrimSuffix(rel, "/")
	if name == "" {
		name = "."
	}
	f, err := w.d.root.Open(name)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	var keys []string
	byKey := map[string]iofs.DirEntry{}
	for _, e := range entries {
		key := rel + e.Name()
		switch {
		case strings.HasPrefix(e.Name(), ".") || !utf8.ValidString(e.Name()):
			continue // no path of the port
		case e.IsDir():
			key += "/"
			// Every path below starts with key: a subtree that is wholly at or before the token, or outside the prefix, is not opened.
			if key < w.after && !strings.HasPrefix(w.after, key) {
				continue
			}
			if !strings.HasPrefix(key, w.prefix) && !strings.HasPrefix(w.prefix, key) {
				continue
			}
		case !e.Type().IsRegular() || key <= w.after || !strings.HasPrefix(key, w.prefix):
			continue
		}
		keys = append(keys, key)
		byKey[key] = e
	}
	slices.Sort(keys)
	for _, key := range keys {
		if len(w.found) >= w.want {
			return nil
		}
		e := byKey[key]
		if e.IsDir() {
			if largefile.ValidPrefix(key) {
				if err := w.dir(key); err != nil {
					return err
				}
			}
			continue
		}
		if !largefile.ValidPath(key) {
			continue
		}
		fi, err := e.Info()
		if errors.Is(err, iofs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		w.found = append(w.found, largefile.Info{Path: key, Size: fi.Size(), Time: fi.ModTime()})
	}
	return nil
}
