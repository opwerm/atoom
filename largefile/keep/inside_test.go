package keep

// What no caller can see: the count of the cache, its order, and the tokens a Keeper holds in memory.

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func cachedPiece(b byte) ([32]byte, []byte) {
	p := []byte{b, b, b, b}
	return sha256.Sum256(p), p
}

func holding(t *testing.T, c *Cache, want ...byte) {
	t.Helper()
	for b := byte(1); b <= 3; b++ {
		sum, _ := cachedPiece(b)
		_, err := os.Stat(c.name(sum))
		if there := err == nil; there != (len(want) > 0 && want[0] == b) {
			t.Errorf("piece %d: there %v", b, there)
		} else if there {
			want = want[1:]
		}
	}
}

// The piece used longest ago goes first, also after a restart.
func TestTheCacheDropsThePieceUsedLongestAgo(t *testing.T) {
	dir := t.TempDir()
	c, err := NewCache(dir, 8)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	c.put(cachedPiece(1))
	c.put(cachedPiece(2))
	sum, _ := cachedPiece(1)
	time.Sleep(20 * time.Millisecond)
	if !c.get(sum, buf) {
		t.Fatal("a piece is gone")
	}
	c.put(cachedPiece(3))
	holding(t, c, 1, 3)
	time.Sleep(20 * time.Millisecond)
	if !c.get(sum, buf) {
		t.Fatal("a piece is gone")
	}
	again, err := NewCache(dir, 4)
	if err != nil {
		t.Fatal(err)
	}
	holding(t, again, 1)
}

// A piece that cannot be removed stays counted.
func TestTheCacheCountsWhatItCouldNotRemove(t *testing.T) {
	dir := t.TempDir()
	c, err := NewCache(dir, 8)
	if err != nil {
		t.Fatal(err)
	}
	c.put(cachedPiece(1))
	c.put(cachedPiece(2))
	pieces := filepath.Join(dir, cacheDir)
	if err := os.Chmod(pieces, 0o500); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(pieces, 0o700) }) //nolint:gosec // the test's own directory
	small, err := NewCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	if small.size != 8 || small.used.Len() != 2 {
		t.Errorf("counted %d bytes of %d pieces, with 8 of 2 on the disk", small.size, small.used.Len())
	}
}

func TestTheTokensInMemoryAreBounded(t *testing.T) {
	m := &memoryTokens{}
	for i := range memoryMost + 10 {
		_ = m.SetToken(context.Background(), "s", strconv.Itoa(i), []byte("t"))
	}
	if len(m.m) != memoryMost {
		t.Errorf("%d tokens", len(m.m))
	}
}
