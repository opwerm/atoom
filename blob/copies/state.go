package copies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type key struct{ store, line string }

// MemoryState keeps the marks in memory, for tests and for a host that needs none across a restart.
type MemoryState struct {
	mu sync.Mutex
	m  map[key][]Mark
}

var _ State = (*MemoryState)(nil)

// NewMemoryState makes an empty one.
func NewMemoryState() *MemoryState { return &MemoryState{m: map[key][]Mark{}} }

// Get returns a copy of the marks.
func (s *MemoryState) Get(_ context.Context, store, line string) ([]Mark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.m[key{store, line}]), nil
}

// Put keeps a copy of the marks.
func (s *MemoryState) Put(_ context.Context, store, line string, marks []Mark) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key{store, line}] = slices.Clone(marks)
	return nil
}

// Forget drops the marks of a line in a store.
func (s *MemoryState) Forget(_ context.Context, store, line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key{store, line})
	return nil
}

// FileState keeps the marks in one local JSON file, which each Put replaces whole: a new file, synced, renamed over the old one. It
// is for one process; a second one that writes the same file loses marks, which costs a second look. A host with a great many lines
// keeps its state in a database instead.
type FileState struct {
	path string

	mu sync.Mutex
	m  stateFile
}

// stateFile is the file: the marks by store and then by line.
type stateFile struct {
	Stores map[string]map[string][]Mark `json:"stores"`
}

var _ State = (*FileState)(nil)

// NewFileState reads the file at path. A file that is not there is an empty state, as a lost one is; a file that cannot be read as
// one is an error, for the host to remove.
func NewFileState(path string) (*FileState, error) {
	s := &FileState{path: path}
	b, err := os.ReadFile(filepath.Clean(path))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("copies: the state file: %w", err)
	default:
		if err := json.Unmarshal(b, &s.m); err != nil {
			return nil, fmt.Errorf("copies: the state file %s: %w", path, err)
		}
	}
	if s.m.Stores == nil {
		s.m.Stores = map[string]map[string][]Mark{}
	}
	return s, nil
}

// Get returns a copy of the marks.
func (s *FileState) Get(_ context.Context, store, line string) ([]Mark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.m.Stores[store][line]), nil
}

// Put keeps the marks and writes the file.
func (s *FileState) Put(_ context.Context, store, line string, marks []Mark) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m.Stores[store] == nil {
		s.m.Stores[store] = map[string][]Mark{}
	}
	s.m.Stores[store][line] = slices.Clone(marks)
	if err := s.write(); err != nil {
		return fmt.Errorf("copies: write the state file: %w", err)
	}
	return nil
}

// Forget drops the marks of a line in a store and writes the file, when it held any.
func (s *FileState) Forget(_ context.Context, store, line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m.Stores[store][line]; !ok {
		return nil
	}
	delete(s.m.Stores[store], line)
	if err := s.write(); err != nil {
		return fmt.Errorf("copies: write the state file: %w", err)
	}
	return nil
}

func (s *FileState) write() (err error) {
	b, err := json.Marshal(s.m)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
