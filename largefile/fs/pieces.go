package fs

// The upload in pieces (record 0093, section 4; largefile/docs/parts-design.md). In the directory of the name an upload has two
// files: the data, .up-<32 hex>, sparse, and its state, .up-<32 hex>.state: a header and one record for each piece that was noted.
// Both names start with a dot, so no caller of the port reaches them.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	iofs "io/fs"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"atoom.id/largefile"
)

const (
	upPrefix    = ".up-"
	stateSuffix = ".state"
	upHex       = 32

	// MinPieceBytes is the smallest piece but the last: that of the S3 driver, so that a file one takes the other takes too.
	MinPieceBytes = 5 << 20
	// MaxPieceBytes is the largest piece: that of the S3 driver too.
	MaxPieceBytes = 5 << 30
	// DefaultMaxUploadBytes is the largest file in pieces when [Options.MaxUploadBytes] is 0: that of the S3 driver.
	DefaultMaxUploadBytes = 5 << 40

	stateMagic = "atoomup1"
	// The header: the magic, the size, the piece size, the SHA-256 of the file, that of its path, and the CRC of all before it.
	headerLen = len(stateMagic) + 8 + 8 + 32 + 32 + 4
	recordLen = 4 + 1 + 32 + 4
	// maxRecords is the most that Part writes to a state. Commit may take back each piece once more, and a state is read that far.
	maxRecords = 4 * largefile.MaxPieces
)

var _ largefile.Uploader = (*Driver)(nil)

var (
	// errBusy is a second call on an upload while one runs: it is tried again.
	errBusy = why("fs: another call works on this upload")
	// errOtherPath is a token of an upload of another name: for this one there is no upload, and nothing to remove.
	errOtherPath = why("fs: the token is of an upload of another path")
	// errFull is a state with as many records as it takes.
	errFull = why("fs: the upload takes no more pieces: abort it")
)

type why string

func (w why) Error() string    { return string(w) }
func (w why) LogCause() string { return string(w) }

// PieceLimits are the bounds of an upload in pieces.
func (d *Driver) PieceLimits() largefile.PieceLimits {
	return largefile.PieceLimits{Min: MinPieceBytes, Max: MaxPieceBytes, Count: largefile.MaxPieces, File: d.o.MaxUploadBytes}
}

// step is where the tests end the process.
func (d *Driver) step(name string) {
	if d.at != nil {
		d.at(name)
	}
}

// sync syncs f; the step says to a test that it did.
func (d *Driver) sync(f *os.File, what string) error {
	if err := f.Sync(); err != nil {
		return err
	}
	d.step("sync: " + what)
	return nil
}

// upload is one open upload.
type upload struct {
	d          *Driver
	dirs       []string
	data       string // its name
	state      *os.File
	size       int64
	pieceBytes int64
	sum        [32]byte
	pathSum    [32]byte
	held       map[int][32]byte
	records    int64 // whole records in the state file
}

func (u *upload) pieces() int { return int((u.size-1)/u.pieceBytes + 1) }

func (u *upload) sizeOf(number int) int64 {
	return min(u.pieceBytes, u.size-int64(number-1)*u.pieceBytes)
}

func (u *upload) close() {
	if u.state != nil {
		_ = u.state.Close() // also gives back the lock
	}
}

// dirsOf are the directories above name, with the root, from the top.
func dirsOf(name string) []string {
	dirs := []string{"."}
	for i := range len(name) {
		if name[i] == '/' {
			dirs = append(dirs, name[:i])
		}
	}
	return dirs
}

// dataName is the name of the data of the upload of a token beside path; false for a token of another kind.
func dataName(path string, token []byte) (string, bool) {
	if len(token) != upHex || strings.Trim(string(token), "0123456789abcdef") != "" {
		return "", false
	}
	return path[:strings.LastIndexByte(path, '/')+1] + upPrefix + string(token), true
}

// load opens the upload of a token beside path, with the lock of its state when lock is set.
func (d *Driver) load(path string, token []byte, lock bool) (*upload, error) {
	data, ok := dataName(path, token)
	if !ok {
		return nil, largefile.ErrNoUpload
	}
	if ok, err := d.parents(path); err != nil {
		return nil, err
	} else if !ok {
		return nil, d.noUpload()
	}
	f, err := d.root.OpenFile(data+stateSuffix, os.O_RDWR, 0)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, d.noUpload()
	}
	if err != nil {
		return nil, err
	}
	d.step("load: opened")
	u := &upload{d: d, dirs: dirsOf(path), data: data, state: f, held: map[int][32]byte{}}
	err = u.read(lock)
	if err == nil && u.pathSum != sha256.Sum256([]byte(path)) {
		err = errors.Join(largefile.ErrNoUpload, errOtherPath)
	}
	if err != nil {
		u.close()
		return nil, err
	}
	return u, nil
}

// noUpload is the error for an upload that is not there: a root that is gone, as of a disk that is not mounted, says nothing of
// any upload.
func (d *Driver) noUpload() error {
	if _, err := os.Stat(d.o.Root); err != nil {
		return err
	}
	return largefile.ErrNoUpload
}

func (u *upload) read(lock bool) error {
	if lock {
		if err := unix.Flock(int(u.state.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			if errors.Is(err, unix.EWOULDBLOCK) {
				return errBusy
			}
			return err
		}
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(u.state.Fd()), &st); err != nil {
		return err
	}
	if st.Nlink == 0 {
		return largefile.ErrNoUpload // removed between the open and the lock
	}
	b, err := io.ReadAll(io.LimitReader(u.state, int64(headerLen)+(maxRecords+largefile.MaxPieces)*int64(recordLen)))
	if err != nil {
		return err
	}
	// A header that is not whole is an upload that was never begun.
	if len(b) < headerLen || string(b[:len(stateMagic)]) != stateMagic ||
		crc32.ChecksumIEEE(b[:headerLen-4]) != binary.BigEndian.Uint32(b[headerLen-4:headerLen]) {
		return largefile.ErrNoUpload
	}
	h := b[len(stateMagic):]
	u.size = int64(binary.BigEndian.Uint64(h))           //nolint:gosec // written by this driver
	u.pieceBytes = int64(binary.BigEndian.Uint64(h[8:])) //nolint:gosec // written by this driver
	u.sum = [32]byte(h[16:48])
	u.pathSum = [32]byte(h[48:80])
	if u.size <= 0 || u.pieceBytes <= 0 {
		return largefile.ErrNoUpload
	}
	for rest := b[headerLen:]; len(rest) >= recordLen; rest = rest[recordLen:] {
		u.records++
		r := rest[:recordLen]
		if crc32.ChecksumIEEE(r[:recordLen-4]) != binary.BigEndian.Uint32(r[recordLen-4:]) {
			continue // half written
		}
		n := int(binary.BigEndian.Uint32(r))
		if r[4] == 1 {
			u.held[n] = [32]byte(r[5:37])
		} else {
			delete(u.held, n)
		}
	}
	return nil
}

// note appends one record and syncs it: that a piece is held, or that it is not any more. It goes after the last whole record, so
// that a record which a crash left half written shifts nothing.
func (u *upload) note(number int, held bool, sum [32]byte) error {
	r := make([]byte, recordLen)
	binary.BigEndian.PutUint32(r, uint32(number)) //nolint:gosec // at most 10,000
	if held {
		r[4] = 1
	}
	copy(r[5:], sum[:])
	binary.BigEndian.PutUint32(r[recordLen-4:], crc32.ChecksumIEEE(r[:recordLen-4]))
	if _, err := u.state.WriteAt(r, int64(headerLen)+u.records*int64(recordLen)); err != nil {
		return err
	}
	if err := u.state.Sync(); err != nil {
		return err
	}
	u.records++
	if held {
		u.held[number] = sum
	} else {
		delete(u.held, number)
	}
	return nil
}

// renew makes a resumed upload young again, under its lock, so that Sweep, which judges under the same lock, does not remove it
// while its sender reads what is held. A call that holds the lock works on the upload, and it stays for that. An upload whose
// state is full takes no other bytes for a piece any more: it is removed, and [largefile.ErrNoUpload] makes Begin start anew.
func (u *upload) renew() error {
	fd := int(u.state.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return nil
	} else if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Nlink == 0 {
		return largefile.ErrNoUpload
	}
	if u.records+2 > maxRecords {
		if err := u.remove(); err != nil {
			return err
		}
		return largefile.ErrNoUpload
	}
	now := unix.NsecToTimeval(time.Now().UnixNano())
	return unix.Futimes(fd, []unix.Timeval{now, now})
}

// openData opens the data of an upload. A data file with a second name is the file that Commit linked to its name, and is never
// opened for writing: that would change a file of the store.
func (u *upload) openData(flag int) (*os.File, int64, error) {
	f, err := u.d.root.OpenFile(u.data, flag, 0)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, 0, largefile.ErrNoUpload
	}
	if err != nil {
		return nil, 0, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if flag != os.O_RDONLY && st.Nlink != 1 {
		_ = f.Close()
		return nil, 0, largefile.ErrNoUpload
	}
	return f, st.Size, nil
}

// Begin goes on with the upload of the token, or starts one.
func (d *Driver) Begin(_ context.Context, f largefile.File, pieceBytes int64, token []byte) ([]byte, []largefile.Held, error) {
	dirs, err := d.mkdirs(f.Path)
	if err != nil {
		return nil, nil, err
	}
	switch fi, err := d.root.Lstat(f.Path); {
	case err == nil && fi.IsDir():
		return nil, nil, largefile.ErrPath
	case err == nil:
		return nil, nil, d.taken(dirs)
	case !errors.Is(err, iofs.ErrNotExist):
		return nil, nil, err
	}
	u, err := d.load(f.Path, token, false)
	switch {
	case err == nil:
		defer u.close()
		if u.size != f.Size || u.pieceBytes != pieceBytes || u.sum != f.SHA256 {
			break
		}
		if fi, err := d.root.Lstat(u.data); errors.Is(err, iofs.ErrNotExist) || err == nil && !fi.Mode().IsRegular() {
			break
		} else if err != nil {
			return nil, nil, err
		}
		d.step("begin: loaded")
		if err := u.renew(); errors.Is(err, largefile.ErrNoUpload) {
			break
		} else if err != nil {
			return nil, nil, err
		}
		var held []largefile.Held
		for n := 1; n <= u.pieces(); n++ {
			if sum, ok := u.held[n]; ok {
				held = append(held, largefile.Held{Number: n, SHA256: sum})
			}
		}
		return token, held, nil
	case !errors.Is(err, largefile.ErrNoUpload):
		return nil, nil, err
	}
	next, err := d.start(f, pieceBytes, dirs)
	return next, nil, err
}

// start makes the two files of a new upload. When it fails it removes what it made: nobody has the token of it.
func (d *Driver) start(f largefile.File, pieceBytes int64, dirs []string) (_ []byte, err error) {
	var made []string
	defer func() {
		for _, name := range made {
			if err != nil {
				_ = d.root.Remove(name)
			}
		}
	}()
	var rnd [upHex / 2]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	token := []byte(hex.EncodeToString(rnd[:]))
	data, _ := dataName(f.Path, token)
	header := make([]byte, headerLen)
	n := copy(header, stateMagic)
	binary.BigEndian.PutUint64(header[n:], uint64(f.Size))       //nolint:gosec // a size
	binary.BigEndian.PutUint64(header[n+8:], uint64(pieceBytes)) //nolint:gosec // a size
	copy(header[n+16:], f.SHA256[:])
	pathSum := sha256.Sum256([]byte(f.Path))
	copy(header[n+48:], pathSum[:])
	binary.BigEndian.PutUint32(header[headerLen-4:], crc32.ChecksumIEEE(header[:headerLen-4]))
	for _, w := range []struct {
		name    string
		content []byte
	}{{data, nil}, {data + stateSuffix, header}} {
		out, err := d.root.OpenFile(w.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if err != nil {
			return nil, err
		}
		made = append(made, w.name)
		err = out.Chmod(fileMode)
		if err == nil {
			_, err = out.Write(w.content)
		}
		if err == nil {
			err = out.Sync()
		}
		if err := errors.Join(err, out.Close()); err != nil {
			return nil, err
		}
		d.step("begin: made " + map[bool]string{true: "the data", false: "the state"}[w.content == nil])
	}
	return token, d.syncDirs(dirs)
}

// Part writes a piece at its place, syncs it, and then notes it.
func (d *Driver) Part(ctx context.Context, path string, token []byte, number int, size int64, sum [32]byte, body io.Reader) error {
	u, err := d.load(path, token, true)
	if err != nil {
		return err
	}
	defer u.close()
	if number < 1 || number > u.pieces() || size != u.sizeOf(number) {
		return largefile.ErrDigest
	}
	held, ok := u.held[number]
	if ok && held == sum {
		_, err := io.Copy(io.Discard, body) // it is on disk: the bytes are only checked
		return err
	}
	records := int64(1)
	if ok {
		records = 2
	}
	if u.records+records > maxRecords {
		return errors.Join(largefile.ErrDenied, errFull)
	}
	// Opened before anything is changed: data that is a file of the store is refused here.
	out, _, err := u.openData(os.O_WRONLY)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	if ok {
		// Taken back before its bytes are written over, so that a noted piece is always on disk.
		if err := u.note(number, false, held); err != nil {
			return err
		}
	}
	d.step("part: before the write")
	if _, err := io.CopyBuffer(struct{ io.Writer }{io.NewOffsetWriter(out, int64(number-1)*u.pieceBytes)}, body, make([]byte, largefile.ChunkBytes)); err != nil {
		return err
	}
	d.step("part: written")
	if err := d.sync(out, "a piece"); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	d.step("part: synced")
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := u.note(number, true, sum); err != nil {
		return err
	}
	d.step("part: noted")
	return nil
}

// Commit reads the whole data against the list and the hash of the file, links it to its name, which fails when the name is taken,
// and removes the upload.
func (d *Driver) Commit(ctx context.Context, path string, token []byte, pieces [][32]byte) (bool, error) {
	u, err := d.load(path, token, true)
	if err != nil {
		return false, err
	}
	defer u.close()
	if len(pieces) != u.pieces() {
		return false, largefile.ErrDigest
	}
	for i, p := range pieces {
		if held, ok := u.held[i+1]; !ok || held != p {
			return false, largefile.ErrDigest
		}
	}
	// A call before this one may have linked the data and ended before it removed the upload: then only that is left to do.
	linked := false
	switch at, err := d.root.Lstat(path); {
	case err == nil:
		data, derr := d.root.Lstat(u.data)
		if derr != nil || !os.SameFile(at, data) {
			if err := d.taken(u.dirs); !errors.Is(err, largefile.ErrTaken) {
				return false, err
			}
			return false, largefile.ErrTaken
		}
		linked = true
	case !errors.Is(err, iofs.ErrNotExist):
		return false, err
	}
	if !linked {
		if err := u.check(ctx, pieces); err != nil {
			return false, err
		}
		d.step("commit: checked")
		if err := ctx.Err(); err != nil {
			return false, err
		}
		switch err := d.root.Link(u.data, path); {
		case errors.Is(err, iofs.ErrExist):
			return false, d.taken(u.dirs)
		case err != nil:
			return false, err
		}
		d.step("commit: linked")
	}
	// The name is on disk before the upload goes.
	if err := d.syncDirs(u.dirs); err != nil {
		return false, err
	}
	return true, u.remove()
}

// check reads the data and compares every piece and the whole. A piece that reads wrong is taken back, for the sender to send it
// again.
func (u *upload) check(ctx context.Context, pieces [][32]byte) error {
	in, size, err := u.openData(os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if size != u.size {
		return largefile.ErrDigest
	}
	whole := sha256.New()
	buf := make([]byte, largefile.ChunkBytes)
	var wrong []int
	for i, want := range pieces {
		piece := sha256.New()
		for left := u.sizeOf(i + 1); left > 0; {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := io.ReadFull(in, buf[:min(left, int64(len(buf)))])
			if err != nil {
				return err
			}
			piece.Write(buf[:n])
			whole.Write(buf[:n])
			left -= int64(n)
		}
		if [32]byte(piece.Sum(nil)) != want {
			wrong = append(wrong, i+1)
		}
	}
	for _, n := range wrong {
		if err := u.note(n, false, pieces[n-1]); err != nil {
			return err
		}
	}
	if len(wrong) > 0 || [32]byte(whole.Sum(nil)) != u.sum {
		return largefile.ErrDigest
	}
	// Each piece was synced when it was noted.
	return in.Sync()
}

// removeUploadNames removes, from the directory, every upload's data name that is the file of st: what a crash left between the
// link of Commit and the removal of its upload. The file keeps its other names, and so its bytes.
func removeUploadNames(dir *os.File, st unix.Stat_t) error {
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if len(name) != len(upPrefix)+upHex || !strings.HasPrefix(name, upPrefix) {
			continue
		}
		var other unix.Stat_t
		switch err := unix.Fstatat(int(dir.Fd()), name, &other, unix.AT_SYMLINK_NOFOLLOW); {
		case errors.Is(err, unix.ENOENT):
			continue
		case err != nil:
			return err
		case other.Dev != st.Dev || other.Ino != st.Ino:
			continue
		}
		for _, n := range []string{name, name + stateSuffix} {
			if err := unix.Unlinkat(int(dir.Fd()), n, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
		}
	}
	return nil
}

// remove removes the two names of an upload and syncs its directory. Removing the name of data that Commit linked leaves the file.
func (u *upload) remove() error {
	if err := u.d.root.Remove(u.data); err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return err
	}
	u.d.step("remove: the data")
	if err := u.d.root.Remove(u.data + stateSuffix); err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return err
	}
	return u.d.syncDirs(u.dirs)
}

// Abort removes an upload. It touches no name of the port.
func (d *Driver) Abort(_ context.Context, path string, token []byte) error {
	u, err := d.load(path, token, true)
	if errors.Is(err, errOtherPath) {
		return nil
	}
	if errors.Is(err, largefile.ErrNoUpload) {
		// A state that was not written whole leaves its files: they are removed too.
		data, ours := dataName(path, token)
		if there, perr := d.parents(path); perr != nil || !there || !ours {
			return perr
		}
		return (&upload{d: d, data: data, dirs: dirsOf(path)}).remove()
	}
	if err != nil {
		return err
	}
	defer u.close()
	return u.remove()
}

// Sweep removes the unfinished uploads that nothing has written to or resumed for longer than older, and says how many. The
// driver never does it by itself: the host says when an upload is given up. One that a call works on stays. What it may not read,
// lock or remove stays too: it goes on with the rest, and returns the first such error at the end.
func (d *Driver) Sweep(ctx context.Context, older time.Duration) (removed int, err error) {
	if older <= 0 {
		return 0, errors.New("fs: the age of an upload that is given up is above 0")
	}
	before := time.Now().Add(-older)
	old := func(name string) bool {
		fi, err := d.root.Lstat(name)
		return errors.Is(err, iofs.ErrNotExist) || err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(before)
	}
	var failed error
	passed := func(err error) error {
		if failed == nil {
			failed = err
		}
		return nil
	}
	err = iofs.WalkDir(d.root.FS(), ".", func(name string, e iofs.DirEntry, werr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if errors.Is(werr, iofs.ErrNotExist) {
			return nil
		}
		if werr != nil {
			if name == "." {
				return werr
			}
			_ = passed(werr)
			if e != nil && e.IsDir() {
				return iofs.SkipDir
			}
			return nil
		}
		if e.IsDir() || !strings.HasPrefix(e.Name(), upPrefix) {
			return nil
		}
		data := strings.TrimSuffix(name, stateSuffix)
		suffixed := data != name && len(e.Name()) == len(upPrefix)+upHex+len(stateSuffix)
		if len(e.Name()) != len(upPrefix)+upHex && !suffixed {
			return nil // not a name of an upload
		}
		// An upload with a state is judged once, at its state.
		if data == name {
			switch _, err := d.root.Lstat(name + stateSuffix); {
			case err == nil:
				return nil
			case !errors.Is(err, iofs.ErrNotExist):
				return passed(err)
			}
		}
		// Open for writing: a file system whose flock is a lock of the file's bytes takes no exclusive one without it.
		state, err := d.root.OpenFile(data+stateSuffix, os.O_RDWR, 0)
		if err == nil {
			defer func() { _ = state.Close() }()
			if err := unix.Flock(int(state.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
				return nil // a call works on it
			} else if err != nil {
				return passed(err)
			}
		} else if !errors.Is(err, iofs.ErrNotExist) {
			return passed(err)
		}
		if !old(data) || !old(data+stateSuffix) {
			return nil
		}
		dirs := dirsOf(name)
		if err := (&upload{d: d, data: data, dirs: dirs}).remove(); err != nil {
			return passed(err)
		}
		removed++
		return nil
	})
	return removed, errors.Join(err, failed)
}
