package lockedfile

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"

	"atoom.id/key/purpose"
	"atoom.id/key/software"
)

// refused checks that Create refuses the passphrase with want, zeroes it and makes nothing.
func refused(t *testing.T, passphrase []byte, want error) {
	t.Helper()
	dir := t.TempDir()
	shown := string(passphrase)
	if _, err := Create(filepath.Join(dir, "k"), purpose.ES384, passphrase, Options{}); !errors.Is(err, want) {
		t.Errorf("%q: %v, want %v", shown, err, want)
	}
	wiped(t, passphrase)
	if e, err := os.ReadDir(dir); err != nil || len(e) != 0 {
		t.Errorf("%q: the directory holds %v", shown, e)
	}
}

// A host that uses one slice twice must not get a file that a slice of zeros opens.
func TestASliceUsedTwiceIsRefused(t *testing.T) {
	p := pass()
	if _, err := Create(filepath.Join(t.TempDir(), "a"), purpose.ES384, p, Options{}); err != nil {
		t.Fatal(err)
	}
	refused(t, p, ErrForm)
	path, keyID := realFile(t) // at the real cost, so that the allocations show whether scrypt ran
	if n := allocated(func() {
		for _, size := range []int{1, len(p), 64} {
			if _, err := Open(path, purpose.ES384, keyID, make([]byte, size), Options{}); !errors.Is(err, ErrForm) {
				t.Errorf("%d zeros: %v", size, err)
			}
		}
		if _, err := Open(path, purpose.ES384, keyID, p, Options{}); !errors.Is(err, ErrForm) {
			t.Errorf("the used slice: %v", err)
		}
	}); n > 16<<20 {
		t.Errorf("a slice of zeros allocated %d octets: scrypt ran", n)
	}
}

// What a copy made while another call zeroes the slice can look like: every mix of the passphrase and zeros is refused.
func TestATornCopyIsRefused(t *testing.T) {
	half := len(phrase) / 2
	for _, torn := range [][]byte{
		append(make([]byte, half), phrase[half:]...),
		append([]byte(phrase[:half]), make([]byte, len(phrase)-half)...),
		append([]byte(phrase[:len(phrase)-1]), 0),
	} {
		refused(t, torn, ErrForm)
	}
}

func TestControlCharacters(t *testing.T) {
	for _, c := range []string{"\x00", "\n", "\r", "\r\n", "\t", "\x1f", "\x7f", "\u0080", "\u0085", "\u009f"} {
		refused(t, []byte(phrase+c), ErrForm)
	}
	refused(t, []byte("fourteen chars\n"), ErrForm)
}

// The caller's slice is zero before the work starts, so no later step reads it, and the file is locked with the passphrase.
func TestTheCallWorksOnItsOwnCopy(t *testing.T) {
	keep := checkMemory
	defer func() { checkMemory = keep }()
	p := pass()
	checkMemory = func(int) error {
		wiped(t, p)
		copy(p, "another call writes here")
		return nil
	}
	path := filepath.Join(t.TempDir(), "k")
	k, err := Create(path, purpose.ES384, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	copy(p, pass())
	if _, err := Open(path, purpose.ES384, k.KeyID, p, Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestNotARegularFile(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fifo, "/dev/zero", "/dev/null", t.TempDir()} {
		done := make(chan error, 1)
		go func() {
			_, err := Open(path, purpose.ES384, "id", pass(), Options{})
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, errIrregular) {
				t.Errorf("%s: %v", path, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: Open blocks", path)
			if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil { //nolint:gosec // the FIFO of this test
				_ = w.Close()
			}
			t.Log(<-done)
		}
	}
}

// "link/.." is the parent of the link's target: the temporary file, the entry and the sync are all there.
func TestTheDirectoryIsResolvedOnce(t *testing.T) {
	d := t.TempDir()
	for _, sub := range []string{"base", "other/sub"} {
		if err := os.MkdirAll(filepath.Join(d, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(d, "other", "sub"), filepath.Join(d, "base", "link")); err != nil {
		t.Fatal(err)
	}
	keep := step
	defer func() { step = keep }()
	var besides []string
	step = func(name string) error {
		if name == "link" {
			besides, _ = filepath.Glob(filepath.Join(d, "other", ".tmp-*"))
		}
		return nil
	}
	path := d + "/base/link/../k" // not Join, which cleans
	k, err := Create(path, purpose.ES384, pass(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(besides) != 1 {
		t.Errorf("the temporary file was not beside the entry: %v", besides)
	}
	opens(t, "through the link", path, purpose.ES384, k.KeyID, phrase, Options{}, nil)
	onlyFile(t, filepath.Join(d, "base"), "link")
	if _, err := os.Stat(filepath.Join(d, "other", "k")); err != nil {
		t.Error(err)
	}
}

// fails runs Create with one step that fails.
func fails(t *testing.T, at string, cause error) (string, software.Key, error) {
	t.Helper()
	keep := step
	defer func() { step = keep }()
	step = func(name string) error {
		if name == at {
			return cause
		}
		return nil
	}
	path := filepath.Join(t.TempDir(), "k")
	k, err := Create(path, purpose.ES384, pass(), Options{})
	return path, k, err
}

// A full disk, and a file system without hard links (Linux answers EPERM there): no file, no temporary file, the cause in the error.
func TestAFailedStepLeavesNothing(t *testing.T) {
	for _, c := range []struct {
		at    string
		cause syscall.Errno
	}{{"create", syscall.ENOSPC}, {"write", syscall.ENOSPC}, {"sync", syscall.ENOSPC}, {"link", syscall.ENOSPC}, {"link", syscall.EPERM}} {
		path, k, err := fails(t, c.at, c.cause)
		if !errors.Is(err, c.cause) || errors.Is(err, ErrNotSynced) || k.Octets != nil || k.KeyID != "" || strings.Contains(err.Error(), path) {
			t.Errorf("%s: %v, key %v", c.at, err, k)
		}
		if e, err := os.ReadDir(filepath.Dir(path)); err != nil || len(e) != 0 {
			t.Errorf("%s: the directory holds %v", c.at, e)
		}
	}
}

// A write that the system itself refuses, through the file size limit, as a full disk refuses it.
func TestAWriteThatTheSystemRefuses(t *testing.T) {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	small := limit
	small.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &small); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit) }()
	path := filepath.Join(t.TempDir(), "k")
	_, err := Create(path, purpose.ES384, pass(), Options{})
	if !errors.Is(err, syscall.EFBIG) {
		t.Errorf("%v", err)
	}
	if e, err := os.ReadDir(filepath.Dir(path)); err != nil || len(e) != 0 {
		t.Errorf("the directory holds %v", e)
	}
}

func TestADirectoryThatCannotBeSynced(t *testing.T) {
	path, k, err := fails(t, "syncdir", syscall.EIO)
	if !errors.Is(err, ErrNotSynced) || !errors.Is(err, syscall.EIO) || k.KeyID == "" || k.Octets == nil {
		t.Fatalf("%v, key %v", err, k)
	}
	again := opens(t, "the file that was not synced", path, purpose.ES384, k.KeyID, phrase, Options{}, nil)
	if !bytes.Equal(again.Octets, k.Octets) || again.KeyID != k.KeyID {
		t.Error("the key of Create is not the key in the file")
	}
	onlyFile(t, filepath.Dir(path), "k")
}

// A link that was made and reported an error all the same, as a network file system can: the call succeeds.
func TestALinkThatWorkedAndReportedAnError(t *testing.T) {
	for _, cause := range []syscall.Errno{syscall.EEXIST, syscall.EIO} {
		path, k, err := fails(t, "linked", cause)
		if err != nil {
			t.Fatalf("%v: %v", cause, err)
		}
		again := opens(t, "the linked file", path, purpose.ES384, k.KeyID, phrase, Options{}, nil)
		if !bytes.Equal(again.Octets, k.Octets) {
			t.Errorf("%v: another key", cause)
		}
		onlyFile(t, filepath.Dir(path), "k")
	}
}

// A link that failed while another file has the name, whatever the error says: ErrExists, and that file stays as it is.
func TestALinkThatFailedAndAnotherFileHasTheName(t *testing.T) {
	keep := step
	defer func() { step = keep }()
	path := filepath.Join(t.TempDir(), "k")
	step = func(name string) error {
		if name != "link" {
			return nil
		}
		if err := os.WriteFile(path, []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
		return syscall.EIO
	}
	k, err := Create(path, purpose.ES384, pass(), Options{})
	if !errors.Is(err, ErrExists) || k.Octets != nil || k.KeyID != "" {
		t.Errorf("%v, key %v", err, k)
	}
	if string(read(t, path)) != "theirs" {
		t.Error("the file was changed")
	}
	onlyFile(t, filepath.Dir(path), "k")
}

// The link reported an error and the name cannot be looked at: no key, and the error says that the file may be there.
func TestALookThatFails(t *testing.T) {
	keep := step
	defer func() { step = keep }()
	step = func(name string) error {
		switch name {
		case "linked":
			return syscall.EIO
		case "look":
			return syscall.EACCES
		}
		return nil
	}
	path := filepath.Join(t.TempDir(), "k")
	k, err := Create(path, purpose.ES384, pass(), Options{})
	if !errors.Is(err, syscall.EACCES) || errors.Is(err, ErrExists) || !strings.Contains(err.Error(), "may be there") ||
		strings.Contains(err.Error(), path) || k.Octets != nil || k.KeyID != "" {
		t.Errorf("%v, key %v", err, k)
	}
	onlyFile(t, filepath.Dir(path), "k")
}

const cutAt, cutPath = "ATOOM_LOCKEDFILE_CUT", "ATOOM_LOCKEDFILE_CUTPATH"

// TestCutChild is the process of TestACutAtEachStep: it is killed before one step.
func TestCutChild(t *testing.T) {
	at := os.Getenv(cutAt)
	if at == "" {
		t.Skip("a child of TestACutAtEachStep")
	}
	step = func(name string) error {
		if name == at {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			time.Sleep(time.Minute)
		}
		return nil
	}
	_, err := Create(os.Getenv(cutPath), purpose.ES384, pass(), Options{})
	t.Fatal("not killed", err)
}

// A process that dies leaves either no file or a whole one, and at most one temporary file of ciphertext.
func TestACutAtEachStep(t *testing.T) {
	for _, at := range []string{"create", "write", "sync", "link", "remove", "syncdir"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "k")
		cmd := exec.Command(os.Args[0], "-test.run=^TestCutChild$") //nolint:gosec // this test binary
		cmd.Env = append(os.Environ(), cutAt+"="+at, cutPath+"="+path)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != -1 {
			t.Fatalf("%s: the child was not killed: %v\n%s", at, err, out)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		temporary := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".tmp-") {
				temporary++
				if b := read(t, filepath.Join(dir, e.Name())); len(b) != 0 && !bytes.HasPrefix(b, []byte("age-encryption.org/v1\n")) {
					t.Errorf("%s: a temporary file that is no age file", at)
				}
			}
		}
		linked := at == "remove" || at == "syncdir"
		if _, err := os.Stat(path); linked != (err == nil) || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
			t.Errorf("%s: the file: %v", at, err)
		}
		if want := map[string]int{"write": 1, "sync": 1, "link": 1, "remove": 1}[at]; temporary != want {
			t.Errorf("%s: %d temporary files, want %d", at, temporary, want)
		}
		if linked {
			opensWithAge(t, path)
		}
	}
}

// opensWithAge opens a file whose key_id nobody was told.
func opensWithAge(t *testing.T, path string) {
	t.Helper()
	id, err := age.NewScryptIdentity(phrase)
	if err != nil {
		t.Fatal(err)
	}
	r, err := age.Decrypt(bytes.NewReader(read(t, path)), id)
	if err != nil {
		t.Fatal(err)
	}
	der, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	keyID, _, err := software.Identify(purpose.ES384, der)
	if err != nil {
		t.Fatal(err)
	}
	opens(t, "a file that was cut after the link", path, purpose.ES384, keyID, phrase, Options{}, nil)
}
