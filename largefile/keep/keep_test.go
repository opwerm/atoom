package keep_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/keep"
)

// memory is a store of the port in memory, served by the port's own service: the tests of keep need no driver.
type memory struct {
	mu       sync.Mutex
	files    map[string][]byte
	readOnly bool
}

func (m *memory) MaxFileBytes() int64 { return 1 << 30 }

func (m *memory) Create(_ context.Context, f largefile.File, body io.Reader) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch _, ok := m.files[f.Path]; {
	case m.readOnly:
		return largefile.ErrDenied
	case ok:
		return largefile.ErrTaken
	}
	m.files[f.Path] = b
	return nil
}

func (m *memory) get(path string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[path]
	return b, ok
}

func (m *memory) set(path string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b == nil {
		delete(m.files, path)
		return
	}
	m.files[path] = b
}

func (m *memory) Open(_ context.Context, path string, offset, length int64) (io.ReadCloser, int64, error) {
	b, ok := m.get(path)
	if !ok {
		return nil, 0, largefile.ErrAbsent
	}
	size := int64(len(b))
	b = b[min(offset, size):]
	if length > 0 {
		b = b[:min(length, int64(len(b)))]
	}
	return io.NopCloser(bytes.NewReader(b)), size, nil
}

func (m *memory) Stat(_ context.Context, path string) (largefile.Info, error) {
	b, ok := m.get(path)
	if !ok {
		return largefile.Info{}, largefile.ErrAbsent
	}
	return largefile.Info{Path: path, Size: int64(len(b))}, nil
}

// List answers pages of two, so that the pages are walked.
func (m *memory) List(_ context.Context, prefix, token string, _ int) (page []largefile.Info, next string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range slices.Sorted(maps.Keys(m.files)) {
		if p <= token || !strings.HasPrefix(p, prefix) {
			continue
		}
		if len(page) == 2 {
			return page, page[1].Path, nil
		}
		page = append(page, largefile.Info{Path: p, Size: int64(len(m.files[p]))})
	}
	return page, "", nil
}

func serve(t *testing.T) (*memory, copies.Store) {
	t.Helper()
	m := &memory{files: map[string][]byte{}}
	c, stop := conformance.InProcess(largefile.NewHandler(m, largefile.Options{}))
	t.Cleanup(stop)
	return m, keep.Store(c)
}

// rig is a source directory with its line, and what the copier said.
type rig struct {
	dir    string
	line   copies.Line
	mu     sync.Mutex
	alerts []copies.Alert
}

func newRig(t *testing.T, sizes ...int) *rig {
	t.Helper()
	r := &rig{dir: t.TempDir(), line: copies.Line{Name: "files"}}
	for i, size := range sizes {
		name := "files/" + string(rune('a'+i))
		data := bytes.Repeat([]byte{byte('a' + i)}, size)
		path := filepath.Join(r.dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, data, 0o600)); err != nil {
			t.Fatal(err)
		}
		r.line.Files = append(r.line.Files, copies.File{Name: name, Size: int64(size), SHA256: sha256.Sum256(data), Completed: time.Now()})
	}
	return r
}

func (r *rig) copier(t *testing.T, targets ...copies.Target) *copies.Copier {
	t.Helper()
	c, err := copies.New(copies.Options{
		Source: copies.Dir(r.dir), State: copies.NewMemoryState(), Targets: targets,
		Alert: func(a copies.Alert) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.alerts = append(r.alerts, a)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (r *rig) lines() []copies.Line { return []copies.Line{r.line} }

func (r *rig) said(t *testing.T, want ...copies.Kind) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var got []copies.Kind
	for _, a := range r.alerts {
		got = append(got, a.Kind)
	}
	r.alerts = nil
	if !slices.Equal(got, want) {
		t.Errorf("alerts: %v; want %v", got, want)
	}
}

func TestCopies(t *testing.T) {
	ctx := context.Background()
	// The first file is over the largest message of the port, and the second is empty.
	r := newRig(t, 2*largefile.ReadMaxBytes+5, 0, 100, 200, 300)
	home, homeStore := serve(t)
	out, outStore := serve(t)
	c := r.copier(t,
		copies.Target{Name: "home", Word: copies.Home, Store: homeStore, ReadBack: time.Hour},
		copies.Target{Name: "out", Word: copies.Outside, Store: outStore, ReadBack: time.Hour})
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	has := func(name string, w copies.Word, want bool) {
		t.Helper()
		rep, err := c.Report(ctx, r.lines())
		check(err)
		if rep.Has("files", name, w) != want {
			t.Errorf("%s has %s: %v; want %v", name, w, !want, want)
		}
	}
	check(c.Copy(ctx, r.lines()))
	r.said(t)
	for _, f := range r.line.Files {
		has(f.Name, copies.Home, true)
		has(f.Name, copies.Outside, true)
		if b, ok := out.get(f.Name); !ok || sha256.Sum256(b) != f.SHA256 {
			t.Errorf("%s is not outside", f.Name)
		}
	}
	check(c.ReadBack(ctx, "home", r.lines()))
	r.said(t)

	// What is gone is found by the listing, without reading, and added again. A name the host does not know stays.
	out.set("files/d", nil)
	out.set("files/zz", []byte("unknown"))
	lines := func(context.Context, string, string) ([]copies.Line, error) { return r.lines(), nil }
	for from := ""; ; {
		next, err := c.FindGone(ctx, "out", from, lines)
		check(err)
		if from = next; from == "" {
			break
		}
	}
	r.said(t, copies.BadCopy, copies.Unknown)
	has("files/d", copies.Outside, false)
	check(c.Copy(ctx, r.lines()))
	has("files/d", copies.Outside, true)
	if b, _ := out.get("files/d"); len(b) != 200 {
		t.Errorf("added again: %d bytes", len(b))
	}

	// A copy that is damaged loses its word at the next reading.
	home.set("files/c", bytes.Repeat([]byte("!"), 100))
	check(c.LookAgain(ctx, "home", r.line, "files/c"))
	r.said(t, copies.BadCopy)
	has("files/c", copies.Home, false)
}

func TestWhatAStoreAnswers(t *testing.T) {
	ctx := context.Background()
	m, s := serve(t)
	f := func(data string) copies.File {
		return copies.File{Name: "a", Size: int64(len(data)), SHA256: sha256.Sum256([]byte(data))}
	}
	if _, err := s.Open(ctx, "a"); !errors.Is(err, copies.ErrAbsent) {
		t.Errorf("open: %v", err)
	}
	finder, ok := s.(copies.Finder)
	if !ok {
		t.Fatal("the store is no finder")
	}
	if _, err := finder.Find(ctx, "a"); !errors.Is(err, copies.ErrAbsent) {
		t.Errorf("find: %v", err)
	}
	if err := s.Create(ctx, f("one"), strings.NewReader("one")); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, f("two"), strings.NewReader("two")); !errors.Is(err, copies.ErrTaken) {
		t.Errorf("a second create: %v", err)
	}
	if e, err := finder.Find(ctx, "a"); err != nil || e != (copies.Entry{Name: "a", Size: 3}) {
		t.Errorf("find: %v, %v", e, err)
	}
	m.readOnly = true
	if err := s.Create(ctx, f("one"), strings.NewReader("one")); !errors.Is(err, copies.ErrReadOnly) {
		t.Errorf("a store that takes nothing: %v", err)
	}
}

func TestLimit(t *testing.T) {
	ctx := context.Background()
	_, plain := serve(t)
	if keep.Limit(plain, 0) != plain {
		t.Error("no limit is the store")
	}
	const size, rate = 512 << 10, 2 << 20 // a quarter of a second each way
	s := keep.Limit(plain, rate)
	if _, ok := s.(copies.Finder); !ok {
		t.Error("the finder is lost")
	}
	data := bytes.Repeat([]byte("x"), size)
	f := copies.File{Name: "a", Size: size, SHA256: sha256.Sum256(data)}
	start := time.Now()
	if err := s.Create(ctx, f, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	r, err := s.Open(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d: %v", len(got), err)
	}
	// Both ways share the limit, so the two take the time of both.
	if took := time.Since(start); took < 2*size*time.Second/rate {
		t.Errorf("twice %d bytes at %d a second took %v", size, rate, took)
	}
	// A wait ends with the context.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	f.Name = "b"
	if err := keep.Limit(plain, 100).Create(short, f, bytes.NewReader(data)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a wait: %v", err)
	}
	if _, err := plain.Open(ctx, "b"); !errors.Is(err, copies.ErrAbsent) {
		t.Errorf("an ended upload left: %v", err)
	}
}

// TestPause is the host's loop of record 0093: it ends a running pass and calls nothing more for the store. No alert is raised,
// what was copied keeps its word, and the store takes the rest when it is resumed.
func TestPause(t *testing.T) {
	r := newRig(t, 10, 4<<20)
	out, store := serve(t)
	c := r.copier(t, copies.Target{Name: "out", Word: copies.Outside, Store: keep.Limit(store, 1<<20)})
	ctx, pause := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.CopyStore(ctx, "out", r.lines()) }()
	time.Sleep(500 * time.Millisecond)
	pause()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the pass: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pass did not end")
	}
	r.said(t)
	rep, err := c.Report(context.Background(), r.lines())
	if err != nil || !rep.Has("files", "files/a", copies.Outside) || rep.Has("files", "files/b", copies.Outside) || rep.OldestNotOutside == 0 {
		t.Errorf("paused: %+v, %v", rep, err)
	}
	if _, ok := out.get("files/b"); ok {
		t.Error("half a file is there")
	}
	if err := c.CopyStore(context.Background(), "out", r.lines()); err != nil {
		t.Fatal(err)
	}
	if b, _ := out.get("files/b"); len(b) != 4<<20 {
		t.Errorf("resumed: %d bytes", len(b))
	}
}
