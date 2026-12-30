//go:build unix

package postgres_test

// The tests of the Keeper on the tables, with several processes. The stores are in memory in the test's process, behind the port's
// own services: a child process reaches them on a UNIX socket, and they outlive it. A driver of the port would be a requirement of
// this module that the repository's rules do not allow.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/keep"
	"atoom.id/largefile/postgres"
	"atoom.id/socket"
)

const (
	// late is the Late of these tests: every delete that they delay lands before it.
	late = time.Second

	envSchema = "ATOOM_KILLED_SCHEMA"
	envSocks  = "ATOOM_LF_SOCKETS"
	envPoint  = "ATOOM_LF_POINT"
)

var storeNames = []string{"house", "vault"}

// bytesOf is what a file of a name holds.
func bytesOf(name string) []byte { return []byte("the content of " + name) }

func recordOf(name string) keep.File { return file(name, string(bytesOf(name))) }

func opens(name string) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(bytesOf(name))), nil }
}

// How a delete goes: it lands at once or after a time or never, and its answer comes or not.
type deletion struct {
	lost  bool          // the answer is an error
	after time.Duration // it lands that long after it came
	never bool
}

// shop is a store in memory. It holds two rules for everything that reaches it, and notes each breach:
//   - no delete of a copy whose bytes are right, unless they were given out wrong twice;
//   - no upload takes a name while a delete of it may still land.
type shop struct {
	mu      sync.Mutex
	files   map[string][]byte
	wrong   map[string]int // wrong readings of the bytes that the name holds now
	pending map[string]int // deletes that came and have not landed
	broken  []string
	ops     map[string]int
	landing sync.WaitGroup
	// inPieces makes it a store with uploads in pieces (parts_test.go).
	inPieces bool
	uploads  map[string]*upload

	// The faults; each is called under mu unless it says else.
	corrupt func(name string) bool // this reading gives other bytes
	noRead  func(name string) bool // this reading gets no answer
	lost    func(name string) bool // this upload is taken and its answer is lost
	del     func(name string) deletion
	hold    func(name string) // not under mu: after the bytes of a reading were taken, before they are given
	listing func()            // not under mu: before a page
}

func newShop() *shop {
	return &shop{files: map[string][]byte{}, wrong: map[string]int{}, pending: map[string]int{}, ops: map[string]int{}}
}

var errFault = errors.New("the test's fault")

func (s *shop) MaxFileBytes() int64 { return 1 << 30 }

func (s *shop) Create(_ context.Context, f largefile.File, body io.Reader) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[f.Path]; ok {
		return largefile.ErrTaken
	}
	if s.pending[f.Path] > 0 {
		s.broken = append(s.broken, "an upload of "+f.Path+" while a delete may land")
	}
	s.files[f.Path], s.wrong[f.Path] = b, 0
	s.ops["create"]++
	if s.lost != nil && s.lost(f.Path) {
		return errFault
	}
	return nil
}

func (s *shop) Open(_ context.Context, path string, offset, length int64) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	b, ok := s.files[path]
	b = bytes.Clone(b)
	hold := s.hold
	switch {
	case !ok:
		s.mu.Unlock()
		return nil, 0, largefile.ErrAbsent
	case s.noRead != nil && s.noRead(path):
		s.mu.Unlock()
		return nil, 0, errFault
	case s.corrupt != nil && len(b) > 0 && s.corrupt(path):
		b[0] ^= 1
		s.ops["corrupt"]++
	}
	if !bytes.Equal(b, bytesOf(path)) {
		s.wrong[path]++
	}
	s.mu.Unlock()
	if hold != nil {
		hold(path)
	}
	size := int64(len(b))
	b = b[min(offset, size):]
	if length > 0 {
		b = b[:min(length, int64(len(b)))]
	}
	return io.NopCloser(bytes.NewReader(b)), size, nil
}

func (s *shop) Stat(_ context.Context, path string) (largefile.Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[path]
	if !ok {
		return largefile.Info{}, largefile.ErrAbsent
	}
	return largefile.Info{Path: path, Size: int64(len(b))}, nil
}

// List answers pages of 100.
func (s *shop) List(_ context.Context, prefix, token string, _ int) (page []largefile.Info, next string, err error) {
	s.mu.Lock()
	listing := s.listing
	s.mu.Unlock()
	if listing != nil {
		listing()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range slices.Sorted(maps.Keys(s.files)) {
		if p <= token || !strings.HasPrefix(p, prefix) {
			continue
		}
		if len(page) == 100 {
			return page, page[99].Path, nil
		}
		page = append(page, largefile.Info{Path: p, Size: int64(len(s.files[p]))})
	}
	return page, "", nil
}

// judge notes a delete that would take a copy that is right; mu is held.
func (s *shop) judge(name, when string) {
	if b, ok := s.files[name]; ok && bytes.Equal(b, bytesOf(name)) && s.wrong[name] < 2 {
		s.broken = append(s.broken, fmt.Sprintf("a delete of %s %s: its bytes are right and were read wrong %d times", name, when, s.wrong[name]))
	}
}

func (s *shop) Delete(_ context.Context, path string) error {
	s.mu.Lock()
	s.ops["delete"]++
	s.judge(path, "was sent")
	var d deletion
	if s.del != nil {
		d = s.del(path)
	}
	if !d.never {
		s.pending[path]++
		s.landing.Add(1)
	}
	s.mu.Unlock()
	land := func() {
		defer s.landing.Done()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.judge(path, "landed")
		delete(s.files, path)
		s.wrong[path] = 0
		s.pending[path]--
	}
	switch {
	case d.never:
	case d.after > 0:
		time.AfterFunc(d.after, land)
	default:
		land()
	}
	if d.lost || d.never || d.after > 0 {
		return errFault
	}
	return nil
}

// set writes what the store holds, as the store loses or damages a copy by itself; nil removes it.
func (s *shop) set(name string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wrong[name] = 0
	if b == nil {
		delete(s.files, name)
		return
	}
	s.files[name] = b
}

func (s *shop) right(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[name]
	return ok && bytes.Equal(b, bytesOf(name))
}

func (s *shop) count(op string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ops[op]
}

func (s *shop) faults(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

// hall is the two stores, house and vault, with the tables of one schema.
type hall struct {
	s       *state
	shops   map[string]*shop // nil in a child
	clients map[string]largefile.Client
	deletes map[string]largefile.DeleteClient
	socks   string

	mu     sync.Mutex
	alerts []keep.Alert
}

// lateState is the state of a schema with the Late of these tests.
func lateState(t *testing.T, s *state) *state {
	t.Helper()
	db, err := postgres.New(postgres.Options{Pool: s.pool, Schema: s.schema})
	if err != nil {
		t.Fatal(err)
	}
	db.SetLate(late)
	return &state{DB: db, pool: s.pool, schema: s.schema}
}

// newHall makes the stores and the tables. At the end it requires that no rule of a store was broken.
func newHall(t *testing.T) *hall {
	t.Helper()
	h := &hall{
		s: lateState(t, newState(t, storeNames...)), shops: map[string]*shop{},
		clients: map[string]largefile.Client{}, deletes: map[string]largefile.DeleteClient{},
	}
	// The path of a UNIX socket holds about 108 bytes.
	dir, err := os.MkdirTemp("", "lf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h.socks = dir
	ctx, stopServing := context.WithCancel(context.Background())
	t.Cleanup(stopServing)
	for _, name := range storeNames {
		s := newShop()
		path, handler := largefile.NewHandler(s, largefile.Options{})
		deletePath, deleteHandler := largefile.NewDeleteHandler(s, largefile.Options{})
		client, stop := conformance.InProcess(path, handler)
		t.Cleanup(stop)
		deletes, stopDelete := conformance.InProcessDelete(deletePath, deleteHandler)
		t.Cleanup(stopDelete)
		h.shops[name], h.clients[name], h.deletes[name] = s, client, deletes
		mux := http.NewServeMux()
		mux.Handle(path, handler)
		mux.Handle(deletePath, deleteHandler)
		bound, err := socket.Listen(socket.Config{Socket: filepath.Join(dir, name)})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = bound.Serve(ctx, "/", mux) }()
	}
	t.Cleanup(func() {
		for name, s := range h.shops {
			s.landing.Wait()
			s.mu.Lock()
			for _, b := range s.broken {
				t.Errorf("%s: %s", name, b)
			}
			s.mu.Unlock()
		}
	})
	return h
}

// childHall is the hall as a child process sees it.
func childHall(t *testing.T) *hall {
	t.Helper()
	h := &hall{
		s:       lateState(t, stateOf(t, newPool(t, nil), os.Getenv(envSchema))),
		clients: map[string]largefile.Client{}, deletes: map[string]largefile.DeleteClient{},
	}
	for _, name := range storeNames {
		sock := filepath.Join(os.Getenv(envSocks), name)
		h.clients[name], h.deletes[name] = conformance.Dial(sock), conformance.DialDelete(sock)
	}
	return h
}

// child is the command that runs a test again in a process of its own, to do what the point names.
func (h *hall) child(test, point string) (*exec.Cmd, *bytes.Buffer) {
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), envSchema+"="+h.s.schema, envSocks+"="+h.socks, envPoint+"="+point)
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	return cmd, out
}

// killedAt runs the child and requires that it was killed.
func (h *hall) killedAt(t *testing.T, point string) {
	t.Helper()
	cmd, out := h.child(t.Name()[:strings.IndexByte(t.Name()+"/", '/')], point)
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != -1 {
		t.Fatalf("the process was not killed: %v: %s", err, out)
	}
}

// stoppedAt starts the child and waits until it has stopped itself. resume lets it go on to its end and gives what it wrote.
func (h *hall) stoppedAt(t *testing.T, point string) (resume func() string) {
	t.Helper()
	cmd, out := h.child(t.Name()[:strings.IndexByte(t.Name()+"/", '/')], point)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	t.Cleanup(func() {
		if !ended {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(cmd.Process.Pid, &ws, syscall.WUNTRACED, nil); err != nil || !ws.Stopped() {
		ended = true
		_ = cmd.Wait()
		t.Fatalf("the process did not stop at %s: %v: %s", point, err, out)
	}
	return func() string {
		t.Helper()
		if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
			t.Fatal(err)
		}
		ended = true
		if err := cmd.Wait(); err != nil {
			t.Fatalf("the process: %v: %s", err, out)
		}
		return out.String()
	}
}

// keeper is a Keeper of one store that copies from the other.
func (h *hall) keeper(t *testing.T, store string, change ...func(*keep.KeeperOptions)) *keep.Keeper {
	t.Helper()
	other := storeNames[0]
	if store == other {
		other = storeNames[1]
	}
	o := keep.KeeperOptions{
		Name: store, Client: h.clients[store], Delete: h.deletes[store], Word: copies.Home, ReadBack: time.Hour, Files: h.s,
		From: []keep.Copy{{Name: other, Client: h.clients[other]}},
		Alert: func(a keep.Alert) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.alerts = append(h.alerts, a)
		},
	}
	for _, c := range change {
		c(&o)
	}
	k, err := keep.NewKeeper(o)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (h *hall) heard() []keep.Alert {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.alerts
	h.alerts = nil
	return a
}

// add makes files that both stores hold and the tables know.
func (h *hall) add(t *testing.T, names ...string) {
	t.Helper()
	files := make([]keep.File, len(names))
	for i, n := range names {
		files[i] = recordOf(n)
		for _, store := range storeNames {
			h.shops[store].set(n, bytesOf(n))
		}
	}
	for _, store := range storeNames {
		h.s.record(t, store, files...)
	}
}

// rot damages the copy of the vault and marks it so.
func (h *hall) rot(t *testing.T, name string) {
	t.Helper()
	h.shops["vault"].set(name, []byte("rot"))
	h.s.put(t, "vault", name, bad())
}

// lose removes the copy of the vault and marks it so.
func (h *hall) lose(t *testing.T, name string) {
	t.Helper()
	h.shops["vault"].set(name, nil)
	h.s.put(t, "vault", name, missing())
}

// isRight requires that the vault holds the file and that its mark says so.
func (h *hall) isRight(t *testing.T, name string) {
	t.Helper()
	if !h.shops["vault"].right(name) {
		t.Errorf("%s: the vault does not hold it", name)
	}
	if k := h.s.mark(t, "vault", name); k.Mark.Put.IsZero() || k.Mark.Bad || k.Mark.Missing {
		t.Errorf("%s: the mark is %+v", name, k.Mark)
	}
}

// replace calls Replace until it is nil, waiting as long as a [*keep.WaitError] says, and gives how often it had to wait.
func replace(t *testing.T, k *keep.Keeper, name string) (waited int) {
	t.Helper()
	for {
		err := k.Replace(context.Background(), name, opens(name))
		var wait *keep.WaitError
		switch {
		case err == nil:
			return waited
		case errors.As(err, &wait) && waited < 5:
			waited++
			time.Sleep(wait.For + 20*time.Millisecond)
		default:
			t.Fatalf("Replace of %s: %v", name, err)
		}
	}
}

// hooked calls at with the name of a call of the tables and how often it was made, such as "Mark2": before it for "before PutMark2",
// after it for "PutMark2".
type hooked struct {
	keep.Files
	mu sync.Mutex
	n  map[string]int
	at func(point string)
}

func (f *hooked) call(what string, do func()) {
	f.mu.Lock()
	if f.n == nil {
		f.n = map[string]int{}
	}
	f.n[what]++
	point := fmt.Sprint(what, f.n[what])
	f.mu.Unlock()
	f.at("before " + point)
	do()
	f.at(point)
}

func (f *hooked) Mark(ctx context.Context, store, name string) (k keep.Kept, err error) {
	f.call("Mark", func() { k, err = f.Files.Mark(ctx, store, name) })
	return k, err
}

func (f *hooked) PutMark(ctx context.Context, store, name string, m copies.Mark, rev int64) (ok bool, err error) {
	f.call("PutMark", func() { ok, err = f.Files.PutMark(ctx, store, name, m, rev) })
	return ok, err
}

func (f *hooked) Permit(ctx context.Context, store, name string, rev int64, id [16]byte) (ok bool, err error) {
	f.call("Permit", func() { ok, err = f.Files.Permit(ctx, store, name, rev, id) })
	return ok, err
}

func (f *hooked) Answered(ctx context.Context, store, name string, id [16]byte, deleted bool) (err error) {
	f.call("Answered", func() { err = f.Files.Answered(ctx, store, name, id, deleted) })
	return err
}

func (f *hooked) SetListing(ctx context.Context, store, old, position string, unknown int64) (ok bool, err error) {
	f.call("SetListing", func() { ok, err = f.Files.SetListing(ctx, store, old, position, unknown) })
	return ok, err
}

type deleteHook struct {
	largefile.DeleteClient
	after func()
}

func (d deleteHook) Delete(ctx context.Context, r *connect.Request[largefilev1alpha1.DeleteRequest]) (*connect.Response[largefilev1alpha1.DeleteResponse], error) {
	res, err := d.DeleteClient.Delete(ctx, r)
	d.after()
	return res, err
}
