package keystore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"atoom.id/key/purpose"
)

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
