package fs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	iofs "io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/fs"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/socket"
)

// TestMain also is the driver process of TestAKilledWrite: with childRoot set, this binary serves the driver and nothing else.
func TestMain(m *testing.M) {
	if root := os.Getenv(childRoot); root != "" {
		os.Exit(child(root, os.Getenv(childSocket)))
	}
	os.Exit(m.Run())
}

const (
	childRoot   = "ATOOM_TEST_LARGEFILE_ROOT"
	childSocket = "ATOOM_TEST_LARGEFILE_SOCKET"
)

func child(root, sock string) int {
	d, err := fs.New(fs.Options{Root: root})
	if err != nil {
		return 1
	}
	killAt(d, os.Getenv(childKill))
	path, h := d.Handler()
	if err := socket.Serve(context.Background(), socket.Config{Socket: sock}, path, h); err != nil {
		return 1
	}
	return 0
}

func rootDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	return dir
}

func open(t *testing.T, o fs.Options) (*fs.Driver, largefile.Client) {
	t.Helper()
	d, err := fs.New(o)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(d.Handler())
	t.Cleanup(func() { stop(); _ = d.Close() })
	return d, c
}

func put(c largefile.Client, path, content string) error {
	return largefile.Put(context.Background(), c, fileOf(path, []byte(content)), strings.NewReader(content))
}

func fileOf(path string, b []byte) largefile.File {
	return largefile.File{Path: path, Size: int64(len(b)), SHA256: sha256.Sum256(b)}
}

func stat(c largefile.Client, path string) error {
	_, err := c.Stat(context.Background(), connect.NewRequest(&largefilev1alpha1.StatRequest{Path: path}))
	return err
}

// regular is every regular file under dir, temporary ones too.
func regular(t *testing.T, dir string) (names []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, e iofs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			names = append(names, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// eventually waits for what a driver does after its caller has gone.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not in time: " + what)
		}
	}
}

// pattern gives size bytes without holding them.
type pattern struct{ at, size int64 }

func (p *pattern) Read(b []byte) (int, error) {
	if p.at >= p.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(b)), p.size-p.at))
	for i := range b[:n] {
		at := p.at + int64(i)
		b[i] = byte(at ^ at>>11 ^ at>>23) //nolint:gosec // any byte of it
	}
	p.at += int64(n)
	return n, nil
}

// TestOneChunkInMemory sends and reads a file 64 times the largest message, and watches the heap of both ends.
func TestOneChunkInMemory(t *testing.T) {
	const size = 64 * largefile.ReadMaxBytes // 256 MiB
	const most = 40 << 20                    // what the live heap may grow by: the pieces on their way and a few chunks of both ends
	_, c := open(t, fs.Options{Root: rootDir(t)})
	h := largefile.NewHasher(0)
	if _, err := io.Copy(h, &pattern{size: size}); err != nil {
		t.Fatal(err)
	}
	sums := h.Sum()

	mem := watchHeap()
	ctx := context.Background()
	if err := largefile.Put(ctx, c, sums.File("big"), mem.reader(&pattern{size: size})); err != nil {
		t.Fatal(err)
	}
	r, said, err := largefile.Open(ctx, c, "big", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := sha256.New()
	n, err := io.Copy(mem.writer(got), r)
	_ = r.Close()
	// The same file in pieces, and the check of the whole at Commit.
	if _, err := largefile.PutPieces(ctx, c, "pieces", sums, mem.reader(&pattern{size: size}), largefile.PiecesOptions{}); err != nil {
		t.Fatal(err)
	}
	grown := mem.grown()
	if err != nil || n != size || said != size || [32]byte(got.Sum(nil)) != sums.SHA256 {
		t.Fatalf("read %d of %d: %v", n, said, err)
	}
	t.Logf("a file of %d MiB: the live heap grew by at most %d MiB", size>>20, grown>>20)
	if grown > most {
		t.Errorf("the live heap grew by %d bytes; want at most %d", grown, most)
	}
}

// liveHeap watches the heap of a run: what is LIVE, which the last collection marked ("/gc/heap/live:bytes"), and not what is
// allocated, which also counts the garbage that is not swept yet and so depends on when the collector gets to run. It makes the
// collections itself: at every heapStep of the bytes that pass through its reader or writer, and on a clock for the parts of a
// run where none pass.
type liveHeap struct {
	mu          sync.Mutex
	start, peak uint64
	done        chan struct{}
	wg          sync.WaitGroup
}

const heapStep = 8 << 20

func watchHeap() *liveHeap {
	h := &liveHeap{done: make(chan struct{})}
	h.start = h.look()
	h.wg.Go(func() {
		for {
			select {
			case <-h.done:
				return
			case <-time.After(100 * time.Millisecond):
				h.look()
			}
		}
	})
	return h
}

// look collects, and reads what that collection marked.
func (h *liveHeap) look() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	h.peak = max(h.peak, s[0].Value.Uint64())
	return s[0].Value.Uint64()
}

// grown stops the watch and says by how much the live heap grew at most.
func (h *liveHeap) grown() int64 {
	close(h.done)
	h.wg.Wait()
	return int64(h.peak) - int64(h.start) //nolint:gosec // heap sizes
}

func (h *liveHeap) reader(r io.Reader) io.Reader { return &stepped{h: h, r: r} }

func (h *liveHeap) writer(w io.Writer) io.Writer { return &stepped{h: h, w: w} }

// stepped makes the heap be looked at as the bytes pass.
type stepped struct {
	h *liveHeap
	r io.Reader
	w io.Writer
	n int
}

// pass counts n bytes, and looks at the first of them, at every heapStep and at the end.
func (s *stepped) pass(n int, end bool) {
	before := s.n
	s.n += n
	if end || before == 0 || before/heapStep != s.n/heapStep {
		s.h.look()
	}
}

func (s *stepped) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.pass(n, err != nil) // at the end, whoever collects all before it sends holds all of it
	return n, err
}

func (s *stepped) Write(p []byte) (int, error) {
	s.pass(len(p), false) // while the writer's source still holds p, and whatever p is a part of
	return s.w.Write(p)
}

// TestNothingIsLeft looks on the disk, where the port does not: not even a temporary file stays.
func TestNothingIsLeft(t *testing.T) {
	root := rootDir(t)
	_, c := open(t, fs.Options{Root: root})
	ctx := context.Background()
	d := bytes.Repeat([]byte("x"), 3*largefile.ChunkBytes)
	broke := errors.New("broke")
	for name, r := range map[string]io.Reader{
		"short":  bytes.NewReader(d[:len(d)-1]),
		"long":   io.MultiReader(bytes.NewReader(d), strings.NewReader("y")),
		"other":  bytes.NewReader(bytes.Repeat([]byte("y"), len(d))),
		"broken": io.MultiReader(bytes.NewReader(d[:len(d)/2]), errReader{broke}),
	} {
		if err := largefile.Put(ctx, c, fileOf("a/"+name, d), r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A source that fails right after its last byte: many times, for the failure races with the end of the stream.
	for range 50 {
		for name, size := range map[string]int{"empty": 0, "one": 1, "chunks": 2 * largefile.ChunkBytes} {
			err := largefile.Put(ctx, c, fileOf("a/"+name, d[:size]), io.MultiReader(bytes.NewReader(d[:size]), errReader{broke}))
			if !errors.Is(err, broke) {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	// What the driver does after the caller has gone.
	time.Sleep(200 * time.Millisecond)
	eventually(t, "no file under the root", func() bool { return len(regular(t, root)) == 0 })

	// The writer that loses leaves no temporary file either.
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if err := put(c, "a/one", strings.Repeat("z", largefile.ChunkBytes+i)); err != nil && !largefile.Refused(err, "taken") {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := regular(t, root); !slices.Equal(got, []string{filepath.Join("a", "one")}) {
		t.Errorf("on the disk: %v", got)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// TestAKilledWrite kills the driver process in the middle of an upload. What was answered is there; the unfinished file is not.
func TestAKilledWrite(t *testing.T) {
	root := rootDir(t)
	// A UNIX socket path holds about 108 bytes.
	short, err := os.MkdirTemp("", "lf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	sock := filepath.Join(short, "s")
	serve := func() (largefile.Client, func()) {
		_ = os.Remove(sock)
		cmd := exec.Command(os.Args[0]) //nolint:gosec // this binary
		cmd.Env = append(os.Environ(), childRoot+"="+root, childSocket+"="+sock)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		kill := func() { once.Do(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }) }
		t.Cleanup(kill)
		c := conformance.Dial(sock)
		eventually(t, "the driver serves", func() bool {
			_, err := c.Capabilities(context.Background(), connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
			return err == nil
		})
		return c, kill
	}

	c, kill := serve()
	if err := put(c, "dir/acknowledged", "whole"); err != nil {
		t.Fatal(err)
	}
	d := bytes.Repeat([]byte("x"), 8*largefile.ChunkBytes)
	source, feed := io.Pipe()
	result := make(chan error, 1)
	go func() {
		err := largefile.Put(context.Background(), c, fileOf("dir/unfinished", d), source)
		_ = source.Close()
		result <- err
	}()
	if _, err := feed.Write(d[:4*largefile.ChunkBytes]); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bytes under a temporary name", func() bool {
		for _, n := range regular(t, root) {
			if fi, err := os.Stat(filepath.Join(root, n)); err == nil && strings.HasPrefix(filepath.Base(n), ".tmp-") && fi.Size() > 0 {
				return true
			}
		}
		return false
	})
	kill()
	_ = feed.Close()
	if err := <-result; err == nil {
		t.Fatal("an upload to a killed driver was answered")
	}

	c, _ = serve()
	r, _, err := largefile.Open(context.Background(), c, "dir/acknowledged", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || string(got) != "whole" {
		t.Errorf("the acknowledged file: %q, %v", got, err)
	}
	if err := stat(c, "dir/unfinished"); !largefile.Refused(err, "absent") {
		t.Errorf("the unfinished file: %v", err)
	}
	res, err := c.List(context.Background(), connect.NewRequest(&largefilev1alpha1.ListRequest{}))
	if err != nil || len(res.Msg.GetFiles()) != 1 {
		t.Errorf("listed: %v, %v", res, err)
	}
	if err := put(c, "dir/unfinished", "again"); err != nil {
		t.Errorf("the name is free: %v", err)
	}
}

// TestNothingLeavesTheRoot puts symlinks in the directory: they are served as nothing, and nothing is written through them.
func TestNothingLeavesTheRoot(t *testing.T) {
	root, outside := rootDir(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plain"), []byte("p"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"file": filepath.Join(outside, "secret"), "dir": outside, "within": "plain"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	_, c := open(t, fs.Options{Root: root})
	for _, p := range []string{"file", "dir", "dir/secret", "within"} {
		if err := stat(c, p); !largefile.Refused(err, "absent") {
			t.Errorf("stat %s: %v", p, err)
		}
		if r, _, err := largefile.Open(context.Background(), c, p, 0, 0); err == nil {
			_ = r.Close()
			t.Errorf("read %s: served", p)
		}
	}
	for p, reason := range map[string]string{"dir/new": "path", "dir/a/new": "path", "file": "taken", "within": "taken", "plain/below": "path"} {
		if err := put(c, p, "x"); !largefile.Refused(err, reason) {
			t.Errorf("create %s: %v; want %s", p, err, reason)
		}
	}
	res, err := c.List(context.Background(), connect.NewRequest(&largefilev1alpha1.ListRequest{}))
	if err != nil || len(res.Msg.GetFiles()) != 1 || res.Msg.GetFiles()[0].GetPath() != "plain" {
		t.Errorf("listed: %v, %v", res, err)
	}
	if got := regular(t, outside); !slices.Equal(got, []string{"secret"}) {
		t.Errorf("outside the root: %v", got)
	}
}

// TestConformanceOfDeleting runs the kit with the delete service asked for, and without it.
func TestConformanceOfDeleting(t *testing.T) {
	d, c := open(t, fs.Options{Root: rootDir(t), Logger: slog.New(slog.DiscardHandler)})
	asked, stop := conformance.InProcessDelete(d.DeleteHandler())
	t.Cleanup(stop)
	// The delete service's path on the handler of the first service: what a host has that did not ask.
	_, h := d.Handler()
	notAsked, stop := conformance.InProcessDelete("/", h)
	t.Cleanup(stop)
	for _, o := range []conformance.Options{{Delete: asked, Deletes: true}, {Delete: notAsked}} {
		ran := 0
		for _, res := range conformance.Run(context.Background(), c, o) {
			if res.Err != nil {
				t.Errorf("deletes %v: %s: %v", o.Deletes, res.Name, res.Err)
			}
			if res.Skipped == "" && strings.Contains(res.Name, "delete") {
				ran++
			}
		}
		if want := map[bool]int{true: 4, false: 1}[o.Deletes]; ran != want {
			t.Errorf("deletes %v: %d cases of deleting ran; want %d", o.Deletes, ran, want)
		}
	}
}

// deleter opens a driver with both its services.
func deleter(t *testing.T, o fs.Options) (*fs.Driver, largefile.Client, largefile.DeleteClient) {
	t.Helper()
	d, c := open(t, o)
	dc, stop := conformance.InProcessDelete(d.DeleteHandler())
	t.Cleanup(stop)
	return d, c, dc
}

func del(c largefile.DeleteClient, path string) error {
	_, err := c.Delete(context.Background(), connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: path}))
	return err
}

// there are the names on the disk, all of them.
func there(t *testing.T, dir string) (names []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, e iofs.DirEntry, err error) error {
		if err == nil && p != dir {
			rel, _ := filepath.Rel(dir, p)
			if e.IsDir() {
				rel += "/"
			}
			names = append(names, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// TestADeleteRemovesOneRegularFileAndNothingElse: no directory, no symlink, nothing behind a symlink, no temporary file.
func TestADeleteRemovesOneRegularFileAndNothingElse(t *testing.T) {
	root, outside := rootDir(t), t.TempDir()
	d, _, dc := deleter(t, fs.Options{Root: root})
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(to, at string) {
		t.Helper()
		if err := os.Symlink(to, filepath.Join(root, at)); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(outside, "f"))
	write(filepath.Join(root, "dir/kept"))
	write(filepath.Join(root, "dir/gone"))
	write(filepath.Join(root, "dir/.tmp-1"))
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	link(filepath.Join(outside, "f"), "out")
	link(outside, "outdir")
	link("dir", "indir")
	link("dir/kept", "alias")
	before := there(t, root)

	// Each of these holds no file of the port: success, and nothing is touched.
	for _, p := range []string{"dir", "empty", "out", "alias", "outdir", "indir", "outdir/f", "indir/kept", "dir/kept/below", "none", "none/a"} {
		if err := del(dc, p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
		if err := d.Delete(context.Background(), p); !errors.Is(err, largefile.ErrAbsent) {
			t.Errorf("%s: the driver says %v", p, err)
		}
	}
	for _, p := range []string{"", "../f", "dir/../dir/kept", "dir/.tmp-1", ".", "/dir/kept", "dir/"} {
		if err := del(dc, p); !largefile.Refused(err, "path") {
			t.Errorf("%q: %v", p, err)
		}
		if err := d.Delete(context.Background(), p); !errors.Is(err, largefile.ErrPath) {
			t.Errorf("%q: the driver says %v", p, err)
		}
	}
	if after := there(t, root); !slices.Equal(after, before) {
		t.Errorf("the root had %q and has %q", before, after)
	}
	if after := there(t, outside); !slices.Equal(after, []string{"f"}) {
		t.Errorf("outside: %q", after)
	}
	if err := del(dc, "dir/gone"); err != nil {
		t.Fatal(err)
	}
	if after := there(t, root); slices.Contains(after, "dir/gone") || len(after) != len(before)-1 {
		t.Errorf("after the delete: %q", after)
	}
}

// TestASecondNameKeepsTheFile: bytes that another name holds too would not be gone, so nothing is removed and the call fails.
func TestASecondNameKeepsTheFile(t *testing.T) {
	root := rootDir(t)
	var logs syncBuffer
	_, c, dc := deleter(t, fs.Options{Root: root, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err := put(c, "secret-name", "x"); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, ".tmp-left") // what a process leaves that dies between the link and the removal
	if err := os.Link(filepath.Join(root, "secret-name"), other); err != nil {
		t.Fatal(err)
	}
	if err := del(dc, "secret-name"); !largefile.Refused(err, "engine") {
		t.Errorf("delete: %v", err)
	}
	if got := there(t, root); !slices.Equal(got, []string{".tmp-left", "secret-name"}) {
		t.Errorf("the root: %q", got)
	}
	if s := logs.String(); !strings.Contains(s, "second name") || strings.Contains(s, "secret-name") {
		t.Errorf("the log: %s", s)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := del(dc, "secret-name"); err != nil || len(there(t, root)) != 0 {
		t.Errorf("after the other name is gone: %v", err)
	}
}

// TestADeleteBesideAWrite: a name whose file is on its way holds nothing yet, so the delete succeeds, and the write goes on.
func TestADeleteBesideAWrite(t *testing.T) {
	root := rootDir(t)
	_, c, dc := deleter(t, fs.Options{Root: root})
	body := strings.Repeat("x", 3*largefile.ChunkBytes)
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- largefile.Put(context.Background(), c, fileOf("dir/a", []byte(body)), r) }()
	if _, err := io.WriteString(w, body[:2*largefile.ChunkBytes]); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if m, _ := filepath.Glob(filepath.Join(root, "dir", ".tmp-*")); len(m) == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no temporary file")
		}
	}
	if err := del(dc, "dir/a"); err != nil {
		t.Errorf("delete: %v", err)
	}
	if _, err := io.WriteString(w, body[2*largefile.ChunkBytes:]); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := there(t, root); !slices.Equal(got, []string{"dir/", "dir/a"}) {
		t.Errorf("the root: %q", got)
	}
	// The empty directory stays, so its name is not free for a file.
	if err := del(dc, "dir/a"); err != nil {
		t.Fatal(err)
	}
	if err := put(c, "dir", "x"); !largefile.Refused(err, "path") {
		t.Errorf("a file at the name of an empty directory: %v", err)
	}
	if err := put(c, "dir/a", "y"); err != nil {
		t.Errorf("the name again: %v", err)
	}
}

// TestADeleteOfARootThatIsGone is a failure, never success.
func TestADeleteOfARootThatIsGone(t *testing.T) {
	root := rootDir(t)
	_, _, dc := deleter(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
	if err := os.Rename(root, root+"-gone"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a", "a/b"} {
		if err := del(dc, p); !largefile.Refused(err, "engine") {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestNewRefusesARoot(t *testing.T) {
	dir := t.TempDir()
	wide, file, link := filepath.Join(dir, "wide"), filepath.Join(dir, "file"), filepath.Join(dir, "link")
	good := rootDir(t)
	if err := errors.Join(os.Mkdir(wide, 0o750), os.Chmod(wide, 0o755), os.WriteFile(file, nil, 0o600), os.Symlink(good, link)); err != nil { //nolint:gosec // a mode that is refused
		t.Fatal(err)
	}
	for _, root := range []string{"", filepath.Join(dir, "none"), wide, file, link} {
		if d, err := fs.New(fs.Options{Root: root}); err == nil {
			_ = d.Close()
			t.Errorf("%q was taken", root)
		}
	}
}

// TestAStoreThatFails: a root that is gone is not an empty store, and neither the answer nor the log says a path.
// A directory made in a root with the setgid bit has the bit too, so that what is below keeps the group of the root.
func TestTheSetgidBitIsKept(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a new directory takes the bit of its parent on Linux alone")
	}
	root := rootDir(t)
	if err := os.Chmod(root, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	_, c := open(t, fs.Options{Root: root})
	if err := put(c, "a/b/file", "x"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{
		"a": os.ModeDir | os.ModeSetgid | 0o750, "a/b": os.ModeDir | os.ModeSetgid | 0o750, "a/b/file": 0o640,
	} {
		fi, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s has mode %v, want %v", name, fi.Mode(), want)
		}
	}
}

func TestAStoreThatFails(t *testing.T) {
	root := rootDir(t)
	var logs syncBuffer
	_, c := open(t, fs.Options{Root: root, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	closed := filepath.Join(root, "closed-directory")
	if err := errors.Join(os.Mkdir(closed, 0o750), os.Chmod(closed, 0)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o750) }) //nolint:gosec // to remove it
	if os.Geteuid() != 0 {
		err := put(c, "closed-directory/secret-name", "secret-content")
		if !largefile.Refused(err, "engine") {
			t.Errorf("create: %v", err)
		}
		noValue(t, err.Error()+logs.String(), root)
	}
	if err := errors.Join(os.Chmod(closed, 0o750), os.RemoveAll(root)); err != nil { //nolint:gosec // to remove it
		t.Fatal(err)
	}
	if err := stat(c, "secret-name"); !largefile.Refused(err, "engine") {
		t.Errorf("stat: %v", err)
	}
	_, err := c.List(context.Background(), connect.NewRequest(&largefilev1alpha1.ListRequest{Prefix: "secret-name"}))
	if !largefile.Refused(err, "engine") {
		t.Errorf("list: %v", err)
	}
	if !strings.Contains(logs.String(), "large file store failed") {
		t.Errorf("no log line: %s", logs.String())
	}
	noValue(t, err.Error()+logs.String(), root)
}

func noValue(t *testing.T, text, root string) {
	t.Helper()
	for _, v := range []string{"secret-name", "secret-content", "closed-directory", root} {
		if strings.Contains(text, v) {
			t.Errorf("%q is in: %s", v, text)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestAnUploadThatStalls: the idle time and the largest time of an upload end it, and nothing of it stays.
func TestAnUploadThatStalls(t *testing.T) {
	d := bytes.Repeat([]byte("x"), 64<<10)
	for name, g := range map[string]struct {
		limits largefile.Limits
		every  time.Duration // a byte is sent this often; 0 is never
	}{
		"idle":    {limits: largefile.Limits{UploadIdle: 300 * time.Millisecond}},
		"largest": {limits: largefile.Limits{UploadIdle: time.Minute, UploadMax: 500 * time.Millisecond}, every: 50 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			root := rootDir(t)
			_, c := open(t, fs.Options{Root: root, Limits: g.limits})
			ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			defer cancel()
			source, feed := io.Pipe()
			result := make(chan error, 1)
			go func() {
				err := largefile.Put(ctx, c, fileOf("a", d), source)
				_ = source.Close()
				result <- err
			}()
			fed := make(chan struct{})
			go func() {
				defer close(fed)
				_, err := feed.Write(d[:10])
				for i := 10; err == nil && g.every > 0 && i < len(d); i++ {
					time.Sleep(g.every)
					_, err = feed.Write(d[i : i+1])
				}
			}()
			// The driver gives up and drops what it has.
			eventually(t, "the temporary file is there", func() bool { return len(regular(t, root)) == 1 })
			start := time.Now()
			eventually(t, "the driver drops the upload", func() bool { return len(regular(t, root)) == 0 })
			if waited := time.Since(start); waited > 5*time.Second {
				t.Errorf("after %v", waited)
			}
			// A source that waits is the caller's: it ends it.
			_ = feed.CloseWithError(errors.New("given up"))
			<-fed
			if err := <-result; err == nil {
				t.Error("answered")
			}
		})
	}
}

// TestADownloadThatIsNotTaken: a caller that stops reading does not hold the driver for ever.
func TestADownloadThatIsNotTaken(t *testing.T) {
	_, c := open(t, fs.Options{Root: rootDir(t), Limits: largefile.Limits{DownloadIdle: 200 * time.Millisecond}})
	d := bytes.Repeat([]byte("x"), 32*largefile.ChunkBytes)
	ctx := context.Background()
	if err := largefile.Put(ctx, c, fileOf("a", d), bytes.NewReader(d)); err != nil {
		t.Fatal(err)
	}
	r, _, err := largefile.Open(ctx, c, "a", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	time.Sleep(time.Second)
	if n, err := io.Copy(io.Discard, r); err == nil {
		t.Errorf("all %d bytes came after the wait", n)
	}
}
