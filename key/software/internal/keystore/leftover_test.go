package keystore

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"atoom.id/key/purpose"
)

var rootSetOfTests = purpose.MustNew([]purpose.Declaration{
	{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}},
})

// The same for a root key set, which is renamed into place.
func TestATemporaryRootFileThatIsGoneIsWrittenAgain(t *testing.T) {
	keep := renameFile
	defer func() { renameFile = keep }()
	for _, c := range []struct {
		gone int
		ok   bool
	}{{1, true}, {writeAttempts - 1, true}, {writeAttempts, false}} {
		dir := filepath.Join(t.TempDir(), "state")
		renames := 0
		renameFile = func(old, name string) error {
			if renames++; renames <= c.gone {
				if err := os.Remove(old); err != nil {
					t.Fatal(err)
				}
			}
			return os.Rename(old, name)
		}
		version, err := AddRootVersion(dir, rootSetOfTests, "root", nil)
		if c.ok != (err == nil) || (c.ok && version != 1) || (!c.ok && (!errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), dir))) {
			t.Errorf("gone %d times: version %d, %v", c.gone, version, err)
		}
	}
}

// A directory that cannot be synced, as of a read-only file system, is still opened, and the log says it.
func TestADirectoryThatCannotBeSyncedIsStillOpened(t *testing.T) {
	keep := syncState
	defer func() { syncState = keep }()
	dir := filepath.Join(t.TempDir(), "state")
	set := purpose.MustNew(purpose.Reference())
	synced := 0
	syncState = func(string) error { synced++; return syscall.EROFS }
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	if _, err := Open(dir, set, logger); err != nil || synced != 0 {
		t.Fatalf("an empty directory: synced %d times, %v", synced, err)
	}
	syncState = keep
	s, err := Open(dir, set, logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Ensure("token-signing", ES384); err != nil {
		t.Fatal(err)
	}
	syncState = func(string) error { synced++; return syscall.EROFS }
	s, err = Open(dir, set, logger)
	if err != nil || synced != 1 {
		t.Fatalf("synced %d times, %v", synced, err)
	}
	if _, err := s.PublicKey("token-signing"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "cannot be synced") || !strings.Contains(log.String(), dir) {
		t.Errorf("the log: %s", log.String())
	}
}

// No error of the package holds the path of the state directory, whatever the file system refused; the log has it.
func TestNoErrorHoldsThePath(t *testing.T) {
	keepLink, keepRename := linkFile, renameFile
	defer func() { linkFile, renameFile = keepLink, keepRename }()
	set := purpose.MustNew(purpose.Reference())
	check := func(what, dir string, log *bytes.Buffer, err error) {
		t.Helper()
		switch {
		case err == nil:
			t.Errorf("%s: no error", what)
		case strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), filepath.Base(filepath.Dir(dir))):
			t.Errorf("%s: the error holds the path: %v", what, err)
		case log != nil && !strings.Contains(log.String(), dir):
			t.Errorf("%s: the log does not name the directory: %s", what, log.String())
		}
	}
	open := func() (string, *Store, *bytes.Buffer) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "state")
		log := &bytes.Buffer{}
		s, err := Open(dir, set, slog.New(slog.NewTextHandler(log, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return dir, s, log
	}

	dir, s, log := open()
	linkFile = func(old, name string) error {
		return &os.LinkError{Op: "link", Old: old, New: name, Err: syscall.EPERM}
	}
	_, _, err := s.Ensure("token-signing", ES384)
	check("a link that fails", dir, log, err)
	linkFile = keepLink

	dir, s, log = open()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Ensure("token-signing", ES384)
	check("no temporary file", dir, log, err)

	dir, s, log = open()
	if err := os.Chmod(dir, 0o300); err != nil { //nolint:gosec // it can be written and not opened for the sync
		t.Fatal(err)
	}
	_, _, err = s.Ensure("token-signing", ES384)
	if os.Getuid() != 0 {
		check("no sync", dir, log, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // the mode the driver demands
		t.Fatal(err)
	}

	dir, s, _ = open()
	if _, _, err := s.Ensure("token-signing", ES384); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "token-signing.p8")); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreatedAt("token-signing")
	check("no key file", dir, nil, err)

	dir = filepath.Join(t.TempDir(), "state")
	log = &bytes.Buffer{}
	renameFile = func(old, name string) error {
		return &os.LinkError{Op: "rename", Old: old, New: name, Err: syscall.EPERM}
	}
	_, err = AddRootVersion(dir, rootSetOfTests, "root", slog.New(slog.NewTextHandler(log, nil)))
	check("a rename that fails", dir, log, err)
}

// Another process takes the temporary file of a write for a leftover, because a clock jumped, or it is of an older version that removes
// every one: the key is written again. A file that is gone each time is an error.
func TestATemporaryFileThatIsGoneIsWrittenAgain(t *testing.T) {
	keep := linkFile
	defer func() { linkFile = keep }()
	for _, c := range []struct {
		gone int
		ok   bool
	}{{1, true}, {writeAttempts - 1, true}, {writeAttempts, false}} {
		dir := filepath.Join(t.TempDir(), "state")
		s, err := Open(dir, purpose.MustNew(purpose.Reference()), nil)
		if err != nil {
			t.Fatal(err)
		}
		links := 0
		linkFile = func(old, name string) error {
			if links++; links <= c.gone {
				if err := os.Remove(old); err != nil {
					t.Fatal(err)
				}
			}
			return os.Link(old, name)
		}
		_, created, err := s.Ensure("token-signing", ES384)
		if c.ok != (err == nil) || c.ok != created || (!c.ok && !errors.Is(err, fs.ErrNotExist)) {
			t.Errorf("gone %d times: created %v, %v", c.gone, created, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || (c.ok && len(entries) != 1) || (!c.ok && len(entries) != 0) {
			t.Errorf("gone %d times: the directory holds %v, %v", c.gone, entries, err)
		}
	}
}
