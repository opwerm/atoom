package fs_test

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/fs"
)

// A measurement by hand, not part of the tests: ATOOM_LARGEFILE_MEASURE names a directory on the disk to measure, and a file of
// 512 MiB is copied there by itself and through the port in this process (record 0093, "Measured").
//
//	ATOOM_LARGEFILE_MEASURE=/path/on/a/local/disk go test -run TestMeasure -v -count=1 .
func TestMeasureTheInProcessRoad(t *testing.T) {
	base := os.Getenv("ATOOM_LARGEFILE_MEASURE")
	if base == "" {
		t.Skip("a measurement by hand: ATOOM_LARGEFILE_MEASURE is not set")
	}
	const size = 512 << 20
	dir, err := os.MkdirTemp(base, "measure")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) }) //nolint:gosec // the directory the person who runs it names
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o750); err != nil { //nolint:gosec // in that directory
		t.Fatal(err)
	}
	d, err := fs.New(fs.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(d.Handler())
	defer func() { stop(); _ = d.Close() }()

	source := filepath.Join(dir, "source")
	h := largefile.NewHasher(0)
	out, err := os.Create(source) //nolint:gosec // in the directory the person who runs it names
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.MultiWriter(out, h), &pattern{size: size}); err != nil {
		t.Fatal(err)
	}
	if err := out.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	sums := h.Sum()

	measure := func(what string, run func() error) {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		if err := run(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		t.Logf("%-34s %6.0f MB/s  %9d allocations  %7.1f MiB allocated", what, float64(size)/1e6/took.Seconds(),
			after.Mallocs-before.Mallocs, float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))
	}
	read := func(name string, to io.Writer) error {
		in, err := os.Open(name) //nolint:gosec // in the directory above
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		_, err = io.CopyBuffer(struct{ io.Writer }{to}, struct{ io.Reader }{in}, make([]byte, largefile.ChunkBytes))
		return err
	}
	// A copy through this process's memory, synced, as a driver writes: with and without the SHA-256 of the bytes.
	plain := func(name string, with func(io.Writer) io.Writer) error {
		to, err := os.Create(filepath.Join(dir, name)) //nolint:gosec // in the directory above
		if err != nil {
			return err
		}
		defer func() { _ = to.Close() }()
		if err := read(source, with(to)); err != nil {
			return err
		}
		return to.Sync()
	}
	ctx := context.Background()
	for _, n := range []string{"1", "2", "3"} {
		measure("write: a plain copy", func() error { return plain("copy"+n, func(w io.Writer) io.Writer { return w }) })
		measure("write: a plain copy with SHA-256", func() error {
			return plain("sum"+n, func(w io.Writer) io.Writer { return io.MultiWriter(w, sha256.New()) })
		})
		measure("write: Put in this process", func() error {
			in, err := os.Open(source) //nolint:gosec // in the directory above
			if err != nil {
				return err
			}
			defer func() { _ = in.Close() }()
			return largefile.Put(ctx, c, sums.File("put"+n), in)
		})
		measure("read: the file", func() error { return read(source, io.Discard) })
		measure("read: Open in this process", func() error {
			r, _, err := largefile.Open(ctx, c, "put"+n, 0, 0)
			if err != nil {
				return err
			}
			defer func() { _ = r.Close() }()
			_, err = io.CopyBuffer(struct{ io.Writer }{io.Discard}, r, make([]byte, largefile.ChunkBytes))
			return err
		})
	}
}
