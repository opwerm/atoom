package keep_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/keep"
)

var (
	ctx        = context.Background()
	errStopped = errors.New("stopped here")
	errBroken  = errors.New("the store is away")
)

// shelf is the memory store of the port with a delete, and what a test does to its answers.
type shelf struct {
	*memory

	mu sync.Mutex
	// open, create, stat and list, when set, are called first: an error is the answer.
	open, create, stat, list func(path string) error
	// del is the answer of the delete instead of deleting.
	del  error
	sum  bool // Stat says the SHA-256
	cut  bool // a download breaks off after some bytes
	ops  []string
	gone [][]byte // what was deleted, as it was
}

func (s *shelf) hook(op, path string, f *func(string) error) error {
	s.mu.Lock()
	s.ops = append(s.ops, op+" "+path)
	h := *f
	s.mu.Unlock()
	if h != nil {
		return h(path)
	}
	return nil
}

// count is how often an operation was asked.
func (s *shelf) count(op string) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.ops {
		if len(o) > len(op) && o[:len(op)+1] == op+" " {
			n++
		}
	}
	return n
}

func (s *shelf) Create(ctx context.Context, f largefile.File, body io.Reader) error {
	if err := s.hook("create", f.Path, &s.create); err != nil {
		return err
	}
	return s.memory.Create(ctx, f, body)
}

func (s *shelf) Open(ctx context.Context, path string, offset, length int64) (io.ReadCloser, int64, error) {
	if err := s.hook("open", path, &s.open); err != nil {
		return nil, 0, err
	}
	body, size, err := s.memory.Open(ctx, path, offset, length)
	if err == nil && s.cut {
		body = io.NopCloser(io.MultiReader(io.LimitReader(body, 1), iotest.ErrReader(errBroken)))
	}
	return body, size, err
}

func (s *shelf) Stat(ctx context.Context, path string) (largefile.Info, error) {
	if err := s.hook("stat", path, &s.stat); err != nil {
		return largefile.Info{}, err
	}
	info, err := s.memory.Stat(ctx, path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.get(path); ok && s.sum {
		sum := sha256.Sum256(b)
		info.SHA256 = &sum
	}
	return info, err
}

func (s *shelf) List(ctx context.Context, prefix, token string, size int) ([]largefile.Info, string, error) {
	if err := s.hook("list", token, &s.list); err != nil {
		return nil, "", err
	}
	return s.memory.List(ctx, prefix, token, size)
}

func (s *shelf) Delete(_ context.Context, path string) error {
	s.mu.Lock()
	err := s.del
	s.ops = append(s.ops, "delete "+path)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if b, ok := s.get(path); ok {
		s.mu.Lock()
		s.gone = append(s.gone, b)
		s.mu.Unlock()
		s.set(path, nil)
	}
	return nil
}

type deleteFunc func(context.Context, *connect.Request[largefilev1alpha1.DeleteRequest]) (*connect.Response[largefilev1alpha1.DeleteResponse], error)

func (f deleteFunc) Delete(ctx context.Context, r *connect.Request[largefilev1alpha1.DeleteRequest]) (*connect.Response[largefilev1alpha1.DeleteResponse], error) {
	return f(ctx, r)
}

// world is three stores, a the one of most keepers, with the list of files and the clock of the host.
type world struct {
	t       *testing.T
	files   *fileList
	shelves map[string]*shelf
	clients map[string]largefile.Client
	deletes map[string]largefile.DeleteClient

	mu     sync.Mutex
	clock  time.Time
	alerts []keep.Alert
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{
		t: t, files: newFileList(), clock: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC),
		shelves: map[string]*shelf{}, clients: map[string]largefile.Client{}, deletes: map[string]largefile.DeleteClient{},
	}
	for _, name := range []string{"a", "b", "c"} {
		s := &shelf{memory: &memory{files: map[string][]byte{}}}
		c, stop := conformance.InProcess(largefile.NewHandler(s, largefile.Options{}))
		t.Cleanup(stop)
		d, stopDelete := conformance.InProcessDelete(largefile.NewDeleteHandler(s, largefile.Options{}))
		t.Cleanup(stopDelete)
		w.shelves[name], w.clients[name], w.deletes[name] = s, c, d
	}
	return w
}

func (w *world) now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.clock
}

// pass moves both clocks on.
func (w *world) pass(d time.Duration) {
	w.mu.Lock()
	w.clock = w.clock.Add(d)
	w.mu.Unlock()
	w.files.add(d)
}

func (w *world) keeper(change ...func(*keep.KeeperOptions)) *keep.Keeper {
	w.t.Helper()
	o := keep.KeeperOptions{
		Name: "a", Client: w.clients["a"], Delete: w.deletes["a"], Word: copies.Home, ReadBack: time.Hour, Files: w.files, Now: w.now,
		From: []keep.Copy{{Name: "b", Client: w.clients["b"]}, {Name: "c", Client: w.clients["c"]}},
		Alert: func(a keep.Alert) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.alerts = append(w.alerts, a)
		},
	}
	for _, c := range change {
		c(&o)
	}
	k, err := keep.NewKeeper(o)
	if err != nil {
		w.t.Fatal(err)
	}
	return k
}

// heard gives the alerts since the last call.
func (w *world) heard() []keep.Alert {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.alerts
	w.alerts = nil
	return a
}

func (w *world) said(want ...copies.Kind) {
	w.t.Helper()
	var got []copies.Kind
	for _, a := range w.heard() {
		got = append(got, a.Kind)
	}
	if !slices.Equal(got, want) {
		w.t.Errorf("alerts: %v; want %v", got, want)
	}
}

func data(name string) []byte { return []byte("the bytes of " + name) }

func fileOf(name string) keep.File {
	h := largefile.NewHasher(8)
	_, _ = h.Write(data(name))
	return keep.File{Path: name, Sums: h.Sum()}
}

// opens reads bytes from their start, as often as it is called.
func opens(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// The states of a copy in the store a that the tests start from.
func (w *world) good(name string) {
	w.shelves["a"].set(name, data(name))
	w.files.set("a", name, copies.Mark{Name: name, Put: w.now(), Found: w.now()})
}

func (w *world) bad(name string) {
	w.shelves["a"].set(name, []byte("rot"))
	w.files.set("a", name, copies.Mark{Name: name, Put: w.now(), Bad: true})
}

func (w *world) missing(name string) {
	w.shelves["a"].set(name, nil)
	w.files.set("a", name, copies.Mark{Name: name, Put: w.now(), Bad: true, Missing: true})
}

func (w *world) record(names ...string) {
	for _, n := range names {
		w.files.record(fileOf(n), "a", "b", "c")
	}
}

// isRight says that the store a holds the file, and that the mark says so.
func (w *world) isRight(name string) {
	w.t.Helper()
	if b, ok := w.shelves["a"].get(name); !ok || !bytes.Equal(b, data(name)) {
		w.t.Errorf("%s: the store holds %q", name, b)
	}
	if m := w.files.row("a", name).mark; m.Put.IsZero() || m.Bad || m.Missing {
		w.t.Errorf("%s: the mark is %+v", name, m)
	}
}
