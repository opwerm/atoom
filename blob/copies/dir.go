package copies

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// Dir is a directory that is only read: the files of a log where it is written, as a source, or the directory of a receiver for one
// machine, as a target with [Target.LookOnly]. A name is a path below it; no name leaves it. Files and directories whose name starts
// with a dot are not listed: they are no paths of the port.
func Dir(path string) Store { return dir(path) }

type dir string

// dirPage is the names of one page of a directory's listing. A page reads the whole tree, so it is large.
const dirPage = 10_000

var _ Finder = dir("")

// missing is the error for a name that is not there: a missing directory itself, as of a disk that is not mounted, must not read as
// an empty one.
func (d dir) missing() error {
	if _, err := os.Stat(string(d)); err != nil {
		return err
	}
	return ErrAbsent
}

func (d dir) Open(_ context.Context, name string) (io.ReadCloser, error) {
	f, err := os.OpenInRoot(string(d), name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, d.missing()
	case err != nil:
		return nil, err
	}
	return f, nil
}

func (d dir) Find(_ context.Context, name string) (Entry, error) {
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return Entry{}, err
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Stat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Entry{}, d.missing()
	case err != nil:
		return Entry{}, err
	}
	return Entry{Name: name, Size: fi.Size()}, nil
}

func (dir) Create(context.Context, File, io.Reader) error { return ErrReadOnly }

// List answers the names after token, which is the last name of the page before.
func (d dir) List(ctx context.Context, token string) ([]Entry, string, error) {
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = root.Close() }()
	var found []Entry
	err = fs.WalkDir(root.FS(), ".", func(name string, e fs.DirEntry, err error) error {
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
		case e.IsDir():
			// Every name below starts with the directory and "/": one that sorts wholly before the token is not opened.
			if below := name + "/"; name != "." && below < token && !strings.HasPrefix(token, below) {
				return fs.SkipDir
			}
			return nil
		case !e.Type().IsRegular() || name <= token:
			return nil
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // gone since the directory was read
		}
		if err != nil {
			return err
		}
		found = append(found, Entry{Name: name, Size: fi.Size()})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	// The walk goes directory by directory, and the order of the names is that of their bytes: "a-b" is before "a/b".
	slices.SortFunc(found, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	if len(found) <= dirPage {
		return found, "", nil
	}
	found = found[:dirPage]
	return found, found[dirPage-1].Name, nil
}
