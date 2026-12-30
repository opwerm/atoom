package keystore

import (
	"errors"
	"os"
	"path/filepath"
)

// PlaceFile writes data to a new file at path: a temporary file beside it, made with O_EXCL and mode 0600 and synced, then a hard link to
// the name, which fails when the name is taken (errors.Is finds fs.ErrExist and the file stays as it is), then a sync of the directory. The
// temporary file is removed on every path. The error names no path. It is how the store places its own key files, for package lockedfile,
// whose data is ciphertext.
func PlaceFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := writeTemp(dir, data)
	if err != nil {
		return withoutPath(err)
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Link(tmp, path); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) {
			return le.Err
		}
		return err
	}
	return withoutPath(syncDir(dir))
}
