package keep_test

import (
	"os"
	"path/filepath"
	"testing"

	"atoom.id/largefile/keep"
)

// pieceFiles are the files of the cache in dir, by name.
func pieceFiles(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, ".pieces", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestCache(t *testing.T) {
	const size = 3*piece + 7
	data := content(size)
	f := record(data, piece)
	store, s := newStore(t, "one", data)
	dir := t.TempDir()
	// A file of another beside the cache's directory and in it: neither is touched.
	for _, name := range []string{"other", ".pieces/other"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *keep.Cache) (asked int) {
		t.Helper()
		before := len(store.requests())
		check(t, keep.Reader{Stores: []keep.Copy{s}, Cache: c}.Open, f, data, 0, 0)
		return len(store.requests()) - before
	}
	open := func(most int64) *keep.Cache {
		t.Helper()
		c, err := keep.NewCache(dir, most)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	c := open(size)
	if n := read(c); n != 4 {
		t.Fatalf("%d pieces asked of the store, want 4", n)
	}
	if n := read(c); n != 0 {
		t.Errorf("a second read asked %d", n)
	}
	// A new process finds them.
	if n := read(open(size)); n != 0 {
		t.Errorf("after a start %d were asked", n)
	}

	// A damaged piece is asked again, and then held right.
	for _, name := range pieceFiles(t, dir) {
		if fi, err := os.Stat(name); err == nil && fi.Size() == piece && filepath.Ext(name) == ".piece" {
			b := content(piece)
			b[0] ^= 1
			if err := os.WriteFile(name, b, 0o600); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	c = open(size)
	if n := read(c); n != 1 {
		t.Errorf("after a damaged piece %d were asked, want 1", n)
	}
	if n := read(c); n != 0 {
		t.Errorf("after the repair %d were asked", n)
	}

	// A size of two pieces: two stay, and a half-written one of an ended process goes.
	half := filepath.Join(dir, ".pieces", ".tmp-half")
	if err := os.WriteFile(half, data, 0o600); err != nil {
		t.Fatal(err)
	}
	small := open(2 * piece)
	read(small)
	var total int64
	for _, name := range pieceFiles(t, dir) {
		if filepath.Ext(name) == ".piece" {
			fi, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			total += fi.Size()
		}
	}
	if total > 2*piece || total == 0 {
		t.Errorf("the cache holds %d bytes, want at most %d", total, 2*piece)
	}
	// The one used longest ago went first: the last two pieces are there.
	before := len(store.requests())
	check(t, keep.Reader{Stores: []keep.Copy{s}, Cache: small}.Open, f, data, 2*piece, 0)
	if n := len(store.requests()) - before; n != 0 {
		t.Errorf("the last pieces were asked %d times", n)
	}
	if _, err := os.Stat(half); !os.IsNotExist(err) {
		t.Errorf("the half-written file: %v", err)
	}
	for _, name := range []string{"other", ".pieces/other"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("a file that is not the cache's: %v", err)
		}
	}
}
