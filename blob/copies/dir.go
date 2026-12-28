package copies

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
)

// Dir is a directory that is only read: the files of a log where it is written, as a source, or the directory of a receiver for one
// machine, as a target with [Target.LookOnly]. A name is a path below it; no name leaves it. Files and directories whose name starts
// with a dot are not listed: they are no paths of the port.
func Dir(path string) Store { return dir(path) }

type dir string

func (d dir) Open(_ context.Context, name string) (io.ReadCloser, error) {
	f, err := os.OpenInRoot(string(d), name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A file that is not there, or the directory itself: a missing disk must not read as an empty one.
		if _, serr := os.Stat(string(d)); serr != nil {
			return nil, serr
		}
		return nil, ErrAbsent
	case err != nil:
		return nil, err
	}
	return f, nil
}

func (dir) Create(context.Context, string, int64, io.Reader) error { return ErrReadOnly }

func (d dir) List(ctx context.Context, yield func(string) error) error {
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(name string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case name != "." && strings.HasPrefix(e.Name(), "."):
			if e.IsDir() {
				return fs.SkipDir
			}
			return nil
		case !e.Type().IsRegular():
			return nil
		}
		return yield(name)
	})
}
