package keep_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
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
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	"atoom.id/largefile/keep"
	"atoom.id/socket"
)

const (
	piece = 100 << 10 // the pieces of most tests
	path  = "files/one"
)

// asked is one Open of a store.
type asked struct{ offset, length int64 }

// faulty is a driver over real files in a directory, and what the test does to its answers. A library may not require a driver,
// so it is not atoom.id/largefile/fs; TestOverTheFsDriver reads through that one, as a program.
type faulty struct {
	largefile.Backend // nil: only Open is asked by a reader
	root              string

	mu    sync.Mutex
	asked []asked
	open  int // the bodies that are not closed
	// fault, when set, replaces the body and the size of an answer.
	fault func(ctx context.Context, a asked, body io.Reader, size int64) (io.Reader, int64, error)
}

// file opens a range of the file of a name, as a driver does.
func (f *faulty) file(p string, offset, length int64) (*os.File, io.Reader, int64, error) {
	body, err := os.Open(filepath.Join(f.root, p)) //nolint:gosec // the test's own directory
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(f.root); err != nil {
			return nil, nil, 0, err // a root that is gone is not an empty store
		}
		return nil, nil, 0, largefile.ErrAbsent
	}
	if err != nil {
		return nil, nil, 0, err
	}
	fi, err := body.Stat()
	if err == nil {
		_, err = body.Seek(min(offset, fi.Size()), io.SeekStart)
	}
	if err != nil {
		_ = body.Close()
		return nil, nil, 0, err
	}
	var r io.Reader = body
	if length > 0 {
		r = io.LimitReader(body, length)
	}
	return body, r, fi.Size(), nil
}

func (f *faulty) Open(ctx context.Context, p string, offset, length int64) (io.ReadCloser, int64, error) {
	a := asked{offset, length}
	f.mu.Lock()
	f.asked = append(f.asked, a)
	fault := f.fault
	f.mu.Unlock()
	body, r, size, err := f.file(p, offset, length)
	if err != nil {
		return nil, 0, err
	}
	if fault != nil {
		if r, size, err = fault(ctx, a, r, size); err != nil {
			_ = body.Close()
			return nil, 0, err
		}
	}
	f.mu.Lock()
	f.open++
	f.mu.Unlock()
	return struct {
		io.Reader
		io.Closer
	}{r, closer(func() error {
		f.mu.Lock()
		f.open--
		f.mu.Unlock()
		return body.Close()
	})}, size, nil
}

type closer func() error

func (c closer) Close() error { return c() }

func (f *faulty) requests() []asked {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

func (f *faulty) closed(t *testing.T) {
	t.Helper()
	for range 500 {
		f.mu.Lock()
		open := f.open
		f.mu.Unlock()
		if open == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("a body of the store is still open")
}

// flip changes one byte of the file in the store's directory.
func (f *faulty) flip(t *testing.T, at int64) {
	t.Helper()
	name := filepath.Join(f.root, path)
	b, err := os.ReadFile(name) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	b[at] ^= 1
	if err := os.WriteFile(name, b, 0o600); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
}

func content(n int) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{1})
	_, _ = r.Read(b)
	return b
}

func record(data []byte, pieceBytes int64) keep.File {
	h := largefile.NewHasher(pieceBytes)
	_, _ = h.Write(data)
	return keep.File{Path: path, Sums: h.Sum()}
}

// directory makes the root of a store that holds data under path.
func directory(t *testing.T, data []byte) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o750); err != nil { //nolint:gosec // as the fs driver wants it
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, path), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// newStore makes a store of a directory that holds data under path.
func newStore(t *testing.T, name string, data []byte) (*faulty, keep.Copy) {
	t.Helper()
	f := &faulty{root: directory(t, data)}
	c, stop := conformance.InProcess(largefile.NewHandler(f, largefile.Options{}))
	t.Cleanup(stop)
	return f, keep.Copy{Name: name, Client: c}
}

// heard collects the failures.
type heard struct {
	mu  sync.Mutex
	all []keep.Failure
}

func (h *heard) hear(f keep.Failure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.all = append(h.all, f)
}

// said compares what was heard with "store fault piece offset".
func (h *heard) said(t *testing.T, want ...keep.Failure) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range want {
		want[i].Path = path
	}
	if !slices.Equal(h.all, want) {
		t.Errorf("failures: %+v; want %+v", h.all, want)
	}
	h.all = nil
}

func wrong(store string, k int) keep.Failure {
	return keep.Failure{Store: store, Piece: k, Offset: int64(k) * piece, Fault: keep.WrongBytes}
}

type opener func(context.Context, keep.File, int64, int64) (io.ReadCloser, error)

func both(r keep.Reader) map[string]opener {
	return map[string]opener{"checked": r.Open, "as it is": r.OpenAsIs}
}

func readAll(open opener, f keep.File, offset, length int64) ([]byte, error) {
	r, err := open(context.Background(), f, offset, length)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

func check(t *testing.T, open opener, f keep.File, data []byte, offset, length int64) {
	t.Helper()
	end := int64(len(data))
	if length > 0 {
		end = min(end, offset+length)
	}
	got, err := readAll(open, f, offset, length)
	if err != nil || !bytes.Equal(got, data[offset:end]) {
		t.Errorf("%d from %d: read %d: %v", length, offset, len(got), err)
	}
}

func TestRanges(t *testing.T) {
	const size = 5*piece + 7 // the last piece is short
	data := content(size)
	for name, pieceBytes := range map[string]int64{"small pieces": piece, "one piece": 0, "a piece of several chunks": 2*largefile.ChunkBytes + 3} {
		t.Run(name, func(t *testing.T) {
			data := data
			if pieceBytes > piece {
				data = content(5 << 20)
			}
			size := int64(len(data))
			_, s := newStore(t, "one", data)
			f := record(data, pieceBytes)
			for way, open := range both(keep.Reader{Stores: []keep.Copy{s}}) {
				t.Run(way, func(t *testing.T) {
					for _, c := range [][2]int64{
						{0, 0}, {0, 1}, {0, size}, {1, 0}, {piece - 1, 2}, {piece, piece}, {piece - 5, 2*piece + 10},
						{size - 1, 1}, {size - 9, 0}, {size - 9, 100}, {0, size + 100}, {size, 0}, {size, 5},
					} {
						check(t, open, f, data, c[0], c[1])
					}
					for _, c := range [][2]int64{{size + 1, 0}, {-1, 0}, {0, -1}} {
						if _, err := open(context.Background(), f, c[0], c[1]); err == nil {
							t.Errorf("%v: accepted", c)
						}
					}
				})
			}
		})
	}
}

func TestEmptyFile(t *testing.T) {
	_, s := newStore(t, "one", nil)
	r := keep.Reader{Stores: []keep.Copy{s}}
	for way, open := range both(r) {
		check(t, open, record(nil, piece), nil, 0, 0)
		f := record(nil, piece)
		f.SHA256[0] ^= 1
		if _, err := readAll(open, f, 0, 0); !errors.Is(err, largefile.ErrDigest) {
			t.Errorf("%s, another hash: %v", way, err)
		}
	}
}

func TestAWrongPiece(t *testing.T) {
	data := content(5*piece + 7)
	f := record(data, piece)
	bad, first := newStore(t, "house", data)
	good, second := newStore(t, "vault", data)
	bad.flip(t, 2*piece+100)
	var h heard
	r := keep.Reader{Stores: []keep.Copy{first, second}, Failed: h.hear}

	check(t, r.Open, f, data, 0, 0)
	h.said(t, wrong("house", 2))
	// The wrong piece alone comes from the second store: what was given out is not read again, and the first one is asked for the
	// pieces after it, since a wrong piece says nothing of the others.
	if got := good.requests(); !slices.Equal(got, []asked{{2 * piece, piece}}) {
		t.Errorf("the second store: %v", got)
	}
	if got := bad.requests(); len(got) != 6 || got[3] != (asked{3 * piece, piece}) {
		t.Errorf("the first store: %v", got)
	}
	// A part of the wrong piece, away from the wrong byte, is not given from it.
	check(t, r.Open, f, data, 2*piece+200, 10)
	h.said(t, wrong("house", 2))
	// A part of another piece is.
	check(t, r.Open, f, data, piece, 10)
	h.said(t)

	// As it is, the wrong byte goes out for a part, and a whole read ends in an error that no reader can miss.
	got, err := readAll(r.OpenAsIs, f, 2*piece+100, 1)
	if err != nil || got[0] == data[2*piece+100] {
		t.Errorf("as it is: %v", err)
	}
	h.said(t)
	rc, err := r.OpenAsIs(context.Background(), f, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(rc, make([]byte, len(data))); !errors.Is(err, largefile.ErrDigest) {
		t.Errorf("a whole read as it is, of exactly the size: %v", err)
	}
	if _, err := rc.Read(make([]byte, 1)); !errors.Is(err, largefile.ErrDigest) {
		t.Errorf("the error stays: %v", err)
	}
	_ = rc.Close()
	h.said(t, keep.Failure{Store: "house", Fault: keep.WrongBytes})
}

func TestAWrongRecord(t *testing.T) {
	data := content(3 * piece)
	_, s := newStore(t, "one", data)
	var h heard
	r := keep.Reader{Stores: []keep.Copy{s}, Failed: h.hear}

	f := record(data, piece)
	f.Pieces[1][0] ^= 1
	rc, err := r.Open(context.Background(), f, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	var none *keep.ReadError
	if !errors.As(err, &none) || len(got) != piece || len(none.Failures) != 1 {
		t.Errorf("a wrong hash of a piece: %d bytes, %v", len(got), err)
	}
	h.said(t, wrong("one", 1))

	// Every piece right and the whole wrong: no store is to blame, and the last piece is not given out.
	f = record(data, piece)
	f.SHA256[0] ^= 1
	got, err = readAll(r.Open, f, 0, 0)
	if !errors.Is(err, largefile.ErrDigest) || len(got) != 2*piece {
		t.Errorf("a wrong hash of the whole: %d bytes, %v", len(got), err)
	}
	h.said(t)

	f = record(data, piece)
	f.Pieces = f.Pieces[:2]
	if _, err := r.Open(context.Background(), f, 0, 1); err == nil {
		t.Error("too few piece hashes: accepted")
	}
	f.Pieces = record(data, piece).Pieces
	f.PieceBytes = 0
	if _, err := r.Open(context.Background(), f, 0, 1); err == nil {
		t.Error("no piece size: accepted")
	}
}

func TestNoPieceHashes(t *testing.T) {
	data := content(3 * piece)
	_, s := newStore(t, "one", data)
	r := keep.Reader{Stores: []keep.Copy{s}}
	f := record(data, piece)
	f.Pieces, f.PieceBytes = nil, 0
	check(t, r.Open, f, data, 0, 0)
	check(t, r.Open, f, data, 0, int64(len(data)))
	check(t, r.OpenAsIs, f, data, 5, 10)
	for _, c := range [][2]int64{{5, 10}, {0, 10}, {5, 0}, {int64(len(data)), 0}} {
		if _, err := r.Open(context.Background(), f, c[0], c[1]); !errors.Is(err, keep.ErrNoPieces) {
			t.Errorf("a checked part %v: %v", c, err)
		}
	}
	f.SHA256[0] ^= 1
	if _, err := readAll(r.Open, f, 0, 0); !errors.Is(err, largefile.ErrDigest) {
		t.Errorf("another hash: %v", err)
	}
}

// failing gives n bytes of r and then does what then says.
type failing struct {
	r    io.Reader
	n    int64
	then func() error
}

func (f *failing) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, f.then()
	}
	n, err := f.r.Read(p[:min(int64(len(p)), f.n)])
	f.n -= int64(n)
	return n, err
}

// breaksOff makes every answer fail after n bytes.
func breaksOff(n int64) func(context.Context, asked, io.Reader, int64) (io.Reader, int64, error) {
	return func(_ context.Context, _ asked, body io.Reader, size int64) (io.Reader, int64, error) {
		return &failing{r: body, n: n, then: func() error { return errors.New("the disk") }}, size, nil
	}
}

// stalls makes every answer stop after n bytes until the call ends; -1 stops before the size.
func stalls(n int64) func(context.Context, asked, io.Reader, int64) (io.Reader, int64, error) {
	return func(ctx context.Context, _ asked, body io.Reader, size int64) (io.Reader, int64, error) {
		wait := func() error { <-ctx.Done(); return ctx.Err() }
		if n < 0 {
			return nil, 0, wait()
		}
		return &failing{r: body, n: n, then: wait}, size, nil
	}
}

func TestABreak(t *testing.T) {
	const size, at = 3 * largefile.ChunkBytes, largefile.ChunkBytes
	data := content(size)
	f := record(data, size)
	broken, first := newStore(t, "house", data)
	good, second := newStore(t, "vault", data)
	broken.fault = breaksOff(at)
	var h heard
	r := keep.Reader{Stores: []keep.Copy{first, second}, Failed: h.hear}

	check(t, r.OpenAsIs, f, data, 5, size-10)
	h.said(t, keep.Failure{Store: "house", Piece: 0, Offset: 5 + at, Fault: keep.Unreachable})
	if got := good.requests(); !slices.Equal(got, []asked{{5 + at, size - 10 - at}}) {
		t.Errorf("the next store goes on at the same byte: %v", got)
	}
	check(t, r.Open, f, data, 5, 10)
	h.said(t, keep.Failure{Store: "house", Piece: 0, Fault: keep.Unreachable})

	// A store that breaks off again and again is gone on with while it gives bytes, and no longer once it gives none.
	alone := keep.Reader{Stores: []keep.Copy{first}}
	check(t, alone.OpenAsIs, f, data, 0, 0)
	broken.mu.Lock()
	broken.fault = breaksOff(0)
	broken.mu.Unlock()
	var none *keep.ReadError
	if _, err := readAll(alone.OpenAsIs, f, 0, 0); !errors.As(err, &none) {
		t.Errorf("a store that gives nothing: %v", err)
	}
}

// A store that did not answer is asked after the others for the rest of the read, so its idle time is paid once.
func TestAStall(t *testing.T) {
	data := content(3 * piece)
	f := record(data, piece)
	for name, n := range map[string]int64{"before the size": -1, "in the middle": piece / 2} {
		t.Run(name, func(t *testing.T) {
			slow, first := newStore(t, "house", data)
			_, second := newStore(t, "vault", data)
			slow.fault = stalls(n)
			var h heard
			r := keep.Reader{Stores: []keep.Copy{first, second}, Idle: 300 * time.Millisecond, Failed: h.hear}
			for way, open := range both(r) {
				start := time.Now()
				check(t, open, f, data, 0, 0)
				if took := time.Since(start); took < r.Idle || took > 10*r.Idle {
					t.Errorf("%s took %v", way, took)
				}
				// The driver sends whole chunks, so of the half piece nothing arrives and the failure is at the start.
				h.said(t, keep.Failure{Store: "house", Fault: keep.Unreachable})
			}
			if got := slow.requests(); len(got) != 2 {
				t.Errorf("the stalled store was asked %d times", len(got))
			}
			slow.closed(t)
		})
	}
}

// A driver ends a stream that is not taken for its idle time: a read as it is goes on with a new one, also in the same store.
func TestADriverThatEndsAnIdleStream(t *testing.T) {
	data := content(16 * largefile.ChunkBytes)
	s := &faulty{root: directory(t, data)}
	c, stop := conformance.InProcess(largefile.NewHandler(s, largefile.Options{Limits: largefile.Limits{DownloadIdle: 100 * time.Millisecond}}))
	t.Cleanup(stop)
	var h heard
	r := keep.Reader{Stores: []keep.Copy{{Name: "one", Client: c}}, Failed: h.hear}
	rc, err := r.OpenAsIs(context.Background(), record(data, piece), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	got := make([]byte, 10)
	if _, err := io.ReadFull(rc, got); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	rest, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(append(got, rest...), data) {
		t.Errorf("read %d: %v", len(rest), err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.all) != 1 || h.all[0].Fault != keep.Unreachable || len(s.requests()) != 2 {
		t.Errorf("failures %+v, requests %v", h.all, s.requests())
	}
}

// Reading slowly is not the store's fault, and no store is said to have failed. The idle time is wide, so that a store on a busy
// machine is not late by it.
func TestASlowCaller(t *testing.T) {
	data := content(3 * largefile.ChunkBytes)
	_, s := newStore(t, "one", data)
	var failed []keep.Failure
	r := keep.Reader{Stores: []keep.Copy{s}, Idle: 2 * time.Second, Failed: func(f keep.Failure) { failed = append(failed, f) }}
	for way, open := range both(r) {
		rc, err := open(context.Background(), record(data, piece), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 10)
		if _, err := io.ReadFull(rc, got); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		rest, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(append(got, rest...), data) || len(failed) != 0 {
			t.Errorf("%s: %v, failures %+v", way, err, failed)
		}
	}
}

func TestSizeAndAbsence(t *testing.T) {
	data := content(3 * piece)
	f := record(data, piece)
	for name, c := range map[string]struct {
		damage func(t *testing.T, s *faulty)
		fault  keep.Fault
	}{
		"says another size": {func(_ *testing.T, s *faulty) {
			s.fault = func(_ context.Context, _ asked, body io.Reader, size int64) (io.Reader, int64, error) {
				return body, size + 1, nil
			}
		}, keep.WrongBytes},
		"cut short on disk": {func(t *testing.T, s *faulty) {
			if err := os.Truncate(filepath.Join(s.root, path), piece); err != nil {
				t.Fatal(err)
			}
		}, keep.WrongBytes},
		"gone": {func(t *testing.T, s *faulty) {
			if err := os.Remove(filepath.Join(s.root, path)); err != nil {
				t.Fatal(err)
			}
		}, keep.Gone},
		"a root that is gone": {func(t *testing.T, s *faulty) {
			if err := os.RemoveAll(s.root); err != nil {
				t.Fatal(err)
			}
		}, keep.Unreachable},
	} {
		t.Run(name, func(t *testing.T) {
			bad, first := newStore(t, "house", data)
			_, second := newStore(t, "vault", data)
			c.damage(t, bad)
			var h heard
			r := keep.Reader{Stores: []keep.Copy{first, second}, Failed: h.hear}
			for _, open := range both(r) {
				check(t, open, f, data, 0, 0)
				h.said(t, keep.Failure{Store: "house", Fault: c.fault})
			}
			// From a place past the end of a copy that is cut short.
			for _, open := range both(r) {
				check(t, open, f, data, 2*piece, 0)
				h.said(t, keep.Failure{Store: "house", Piece: 2, Offset: 2 * piece, Fault: c.fault})
			}
		})
	}
}

// raw is a driver that does not keep the rules of the port: it sends what the test says after the size.
type raw struct {
	largefilev1alpha1connect.UnimplementedLargeFileServiceHandler
	size   int
	chunks [][]byte
}

func (s raw) Read(_ context.Context, _ *connect.Request[largefilev1alpha1.ReadRequest], stream *connect.ServerStream[largefilev1alpha1.ReadResponse]) error {
	err := stream.Send(&largefilev1alpha1.ReadResponse{Content: &largefilev1alpha1.ReadResponse_Size{Size: uint64(s.size)}}) //nolint:gosec // a size
	for _, c := range s.chunks {
		if err == nil {
			err = stream.Send(&largefilev1alpha1.ReadResponse{Content: &largefilev1alpha1.ReadResponse_Chunk{Chunk: c}})
		}
	}
	return err
}

func rawStore(t *testing.T, name string, s raw) keep.Copy {
	t.Helper()
	c, stop := conformance.InProcess(largefilev1alpha1connect.NewLargeFileServiceHandler(s))
	t.Cleanup(stop)
	return keep.Copy{Name: name, Client: c}
}

func TestTooFewAndTooMany(t *testing.T) {
	data := content(2 * piece)
	f := record(data, int64(len(data)))
	for name, chunks := range map[string][][]byte{
		"too few":            {data[:piece]},
		"too many at once":   {append(slices.Clone(data), 'x')},
		"too many after all": {data[:len(data)-1], []byte("xy")},
	} {
		t.Run(name, func(t *testing.T) {
			first := rawStore(t, "house", raw{size: len(data), chunks: chunks})
			_, second := newStore(t, "vault", data)
			var h heard
			r := keep.Reader{Stores: []keep.Copy{first, second}, Failed: h.hear}
			for _, open := range both(r) {
				check(t, open, f, data, 0, 0)
				h.mu.Lock()
				if len(h.all) != 1 || h.all[0].Fault != keep.WrongBytes || h.all[0].Store != "house" {
					t.Errorf("failures: %+v", h.all)
				}
				h.all = nil
				h.mu.Unlock()
			}
		})
	}
}

func TestEveryStore(t *testing.T) {
	data := content(3 * piece)
	f := record(data, piece)
	wrongOne, first := newStore(t, "house", data)
	gone, second := newStore(t, "vault", data)
	good, third := newStore(t, "far", data)
	wrongOne.flip(t, piece)
	if err := os.Remove(filepath.Join(gone.root, path)); err != nil {
		t.Fatal(err)
	}
	// A store that nothing serves.
	p, h := largefile.NewHandler(good, largefile.Options{})
	dead, stop := conformance.InProcess(p, h)
	stop()
	stores := []keep.Copy{first, second, {Name: "off", Client: dead}, third}
	r := keep.Reader{Stores: stores}
	check(t, r.Open, f, data, 0, 0) // only the last one has it all

	good.flip(t, piece+1)
	for way, open := range both(r) {
		_, err := readAll(open, f, piece, 10)
		if way == "as it is" {
			if err != nil {
				t.Errorf("%s: %v", way, err)
			}
			continue
		}
		var none *keep.ReadError
		want := "keep: no store gives the file at offset 102400: house: wrong bytes; vault: gone; off: unreachable; far: wrong bytes"
		if !errors.As(err, &none) || err.Error() != want {
			t.Errorf("%s: %v", way, err)
		}
	}
	for way, open := range both(keep.Reader{Stores: stores[1:3]}) {
		var none *keep.ReadError
		if _, err := open(context.Background(), f, 0, 0); !errors.As(err, &none) || len(none.Failures) != 2 ||
			strings.Contains(err.Error(), path) {
			t.Errorf("%s: %v", way, err)
		}
	}
	if _, err := (keep.Reader{}).Open(context.Background(), f, 0, 0); err == nil {
		t.Error("no store: accepted")
	}
}

func TestACancel(t *testing.T) {
	data := content(3 * largefile.ChunkBytes)
	f := record(data, largefile.ChunkBytes)
	for _, way := range []string{"checked", "as it is"} {
		t.Run(way, func(t *testing.T) {
			slow, first := newStore(t, "house", data)
			other, second := newStore(t, "vault", data)
			slow.fault = func(ctx context.Context, a asked, body io.Reader, size int64) (io.Reader, int64, error) {
				switch {
				case a.length > largefile.ChunkBytes: // the one stream of a read as it is: a chunk, then nothing
					return stalls(largefile.ChunkBytes)(ctx, a, body, size)
				case a.offset == 0: // the first piece of a checked read
					return body, size, nil
				}
				return stalls(0)(ctx, a, body, size)
			}
			var h heard
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rc, err := both(keep.Reader{Stores: []keep.Copy{first, second}, Failed: h.hear})[way](ctx, f, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rc.Close() }()
			time.AfterFunc(200*time.Millisecond, cancel)
			start := time.Now()
			if _, err := io.ReadAll(rc); !errors.Is(err, context.Canceled) {
				t.Errorf("read: %v", err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
			h.said(t)
			if len(other.requests()) != 0 {
				t.Error("the next store was asked")
			}
			slow.closed(t)
			// Ended before the start.
			if _, err := both(keep.Reader{Stores: []keep.Copy{first}, Failed: h.hear})[way](ctx, f, 0, 0); !errors.Is(err, context.Canceled) {
				t.Errorf("open: %v", err)
			}
			h.said(t)
		})
	}
}

func TestCloseEarly(t *testing.T) {
	data := content(8 * largefile.ChunkBytes)
	s, c := newStore(t, "one", data)
	r := keep.Reader{Stores: []keep.Copy{c}}
	f := record(data, largefile.ChunkBytes)
	check(t, r.Open, f, data, 0, 10) // the connection is there
	before := runtime.NumGoroutine()
	for way, open := range both(r) {
		for range 20 {
			rc, err := open(context.Background(), f, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rc.Read(make([]byte, 10)); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(rc.Close(), rc.Close()); err != nil {
				t.Fatal(err)
			}
			if _, err := rc.Read(make([]byte, 10)); err == nil {
				t.Errorf("%s: a read after close", way)
			}
		}
	}
	s.closed(t)
	for i := 0; runtime.NumGoroutine() > before+2; i++ {
		if i == 500 {
			t.Fatalf("goroutines: %d, before %d", runtime.NumGoroutine(), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fsProgram builds the program of atoom.id/largefile/fs: a process is how a test of a library reads from a driver.
var fsProgram = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "keep-fs")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "fs")
	build := exec.Command("go", "build", "-o", bin, "./cmd/fs") //nolint:gosec // fixed arguments
	build.Dir = filepath.Join("..", "fs")
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return bin, nil
})

// TestMain removes what fsProgram built.
func TestMain(m *testing.M) {
	code := m.Run()
	if bin, err := fsProgram(); err == nil {
		_ = os.RemoveAll(filepath.Dir(bin))
	}
	os.Exit(code)
}

// serveFs runs the fs driver over root on a socket.
func serveFs(t *testing.T, name, root string) keep.Copy {
	t.Helper()
	bin, err := fsProgram()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "s") // short: a socket path has a small bound
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	cmd := exec.Command(bin, "serve", "--socket", sock, "--root", root) //nolint:gosec // the test's own
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	c := largefilev1alpha1connect.NewLargeFileServiceClient(socket.Client(sock), "http://largefile")
	for i := 0; ; i++ {
		if _, err := c.Capabilities(context.Background(), connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{})); err == nil {
			return keep.Copy{Name: name, Client: c}
		} else if i == 500 {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOverTheFsDriver(t *testing.T) {
	const size = 5*piece + 7
	data := content(size)
	f := record(data, piece)
	roots := []string{directory(t, data), directory(t, data)}
	var h heard
	r := keep.Reader{Stores: []keep.Copy{serveFs(t, "house", roots[0]), serveFs(t, "vault", roots[1])}, Failed: h.hear}
	all := func() {
		t.Helper()
		for _, open := range both(r) {
			for _, c := range [][2]int64{{0, 0}, {piece - 1, 2}, {size - 9, 100}, {size, 0}} {
				check(t, open, f, data, c[0], c[1])
			}
		}
	}
	all()
	h.said(t)

	(&faulty{root: roots[0]}).flip(t, 2*piece)
	check(t, r.Open, f, data, 0, 0)
	h.said(t, wrong("house", 2))

	if err := os.Truncate(filepath.Join(roots[0], path), piece); err != nil {
		t.Fatal(err)
	}
	check(t, r.Open, f, data, 0, 0)
	h.said(t, keep.Failure{Store: "house", Fault: keep.WrongBytes})

	if err := os.Remove(filepath.Join(roots[0], path)); err != nil {
		t.Fatal(err)
	}
	check(t, r.OpenAsIs, f, data, 0, 0)
	h.said(t, keep.Failure{Store: "house", Fault: keep.Gone})
}

// TestOnePieceInMemory reads a file 32 pieces long, and watches the heap of both ends.
func TestOnePieceInMemory(t *testing.T) {
	const size = 32 * largefile.PieceBytes // 256 MiB
	const most = 40 << 20                  // what the live heap may grow by: one piece and a few chunks of both ends
	s, c := newStore(t, "one", nil)
	out, err := os.Create(filepath.Join(s.root, path))
	if err != nil {
		t.Fatal(err)
	}
	h := largefile.NewHasher(0)
	block := content(largefile.ChunkBytes + 1)
	for n := 0; n < size; {
		m, err := io.MultiWriter(out, h).Write(block[:min(len(block), size-n)])
		if err != nil {
			t.Fatal(err)
		}
		n += m
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	f := keep.File{Path: path, Sums: h.Sum()}

	for way, open := range both(keep.Reader{Stores: []keep.Copy{c}}) {
		mem := watchHeap()
		rc, err := open(context.Background(), f, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := sha256.New()
		n, err := io.Copy(mem.writer(got), rc)
		_ = rc.Close()
		grown := mem.grown()
		if err != nil || n != size || [32]byte(got.Sum(nil)) != f.SHA256 {
			t.Fatalf("%s: read %d: %v", way, n, err)
		}
		t.Logf("%s, a file of %d MiB: the live heap grew by at most %d MiB", way, size>>20, grown>>20)
		if grown > most {
			t.Errorf("%s: the live heap grew by %d bytes; want at most %d", way, grown, most)
		}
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

func (h *liveHeap) writer(w io.Writer) io.Writer { return &stepped{h: h, w: w} }

// stepped makes the heap be looked at as the bytes pass.
type stepped struct {
	h *liveHeap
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

func (s *stepped) Write(p []byte) (int, error) {
	s.pass(len(p), false) // while the writer's source still holds p, and whatever p is a part of
	return s.w.Write(p)
}
