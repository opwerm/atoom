package keep

// The cache (record 0093, section 4; largefile/docs/cache-design.md): pieces of files on a local disk, as they are stored.

import (
	"cmp"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The names of the cache: its directory below the one the host names, and in it a piece by its hash and a piece on its way. No
// path of the port starts with a dot, so none of them is a file of a store.
const (
	cacheDir    = ".pieces"
	cacheSuffix = ".piece"
	cacheTemp   = ".tmp-"
)

// Cache keeps pieces that a [Reader] has checked, so that a far store is asked for them once. It holds at most its largest size,
// drops the piece used longest ago first, and checks a piece each time it serves it. It is for one process, and may be used by
// several goroutines. Nothing depends on what it holds: a failure of its disk is only a miss.
type Cache struct {
	dir string
	max int64

	mu   sync.Mutex
	size int64
	used *list.List // of cached, the one used last at the front
	at   map[[32]byte]*list.Element
}

type cached struct {
	sum  [32]byte
	size int64
}

// NewCache opens the cache of at most maxBytes in dir, which is made when it is not there, with the pieces it holds already.
func NewCache(dir string, maxBytes int64) (*Cache, error) {
	if dir == "" || maxBytes <= 0 {
		return nil, errors.New("keep: a cache has a directory and a largest size above 0")
	}
	c := &Cache{dir: filepath.Join(dir, cacheDir), max: maxBytes, used: list.New(), at: map[[32]byte]*list.Element{}}
	if err := os.MkdirAll(c.dir, 0o750); err != nil {
		return nil, fmt.Errorf("keep: the cache: %w", err)
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, fmt.Errorf("keep: the cache: %w", err)
	}
	type found struct {
		cached
		at time.Time
	}
	var all []found
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), cacheTemp) {
			_ = os.Remove(filepath.Join(c.dir, e.Name()))
			continue
		}
		name, ok := strings.CutSuffix(e.Name(), cacheSuffix)
		sum, err := hex.DecodeString(name)
		if !ok || err != nil || len(sum) != sha256.Size {
			continue // not the cache's
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			all = append(all, found{cached{[32]byte(sum), fi.Size()}, fi.ModTime()})
		}
	}
	slices.SortFunc(all, func(a, b found) int { return cmp.Or(a.at.Compare(b.at), slices.Compare(a.sum[:], b.sum[:])) })
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range all {
		c.add(f.cached)
	}
	return c, nil
}

func (c *Cache) name(sum [32]byte) string {
	return filepath.Join(c.dir, hex.EncodeToString(sum[:])+cacheSuffix)
}

// add takes a piece that is on the disk into the count, and drops the oldest until the size holds. mu is held.
func (c *Cache) add(p cached) {
	if e, ok := c.at[p.sum]; ok {
		c.used.MoveToFront(e)
		return
	}
	c.at[p.sum] = c.used.PushFront(p)
	c.size += p.size
	// From the oldest on, each once: one whose file cannot be removed stays counted.
	for e := c.used.Back(); e != nil && c.size > c.max; {
		newer := e.Prev()
		c.drop(e.Value.(cached).sum) //nolint:forcetypeassert // the list holds only these
		e = newer
	}
}

// drop removes a piece, and counts it out only when its file is gone. mu is held.
func (c *Cache) drop(sum [32]byte) {
	e, ok := c.at[sum]
	if !ok {
		return
	}
	if err := os.Remove(c.name(sum)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	c.size -= c.used.Remove(e).(cached).size //nolint:forcetypeassert // the list holds only these
	delete(c.at, sum)
}

// get fills buf with the piece of the hash sum, and says whether the cache holds it right.
func (c *Cache) get(sum [32]byte, buf []byte) bool {
	c.mu.Lock()
	_, ok := c.at[sum]
	c.mu.Unlock()
	if !ok {
		return false
	}
	right := false
	if f, err := os.Open(c.name(sum)); err == nil {
		var more [1]byte
		_, err := io.ReadFull(f, buf)
		n, _ := f.Read(more[:])
		right = err == nil && n == 0 && sha256.Sum256(buf) == sum
		_ = f.Close()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.at[sum]
	switch {
	case !right:
		c.drop(sum)
	case ok:
		c.used.MoveToFront(e)
		now := time.Now()
		_ = os.Chtimes(c.name(sum), now, now) // the order after a restart
	}
	return right
}

// put keeps a piece that has been checked. It is not synced: a piece is checked when it is served.
func (c *Cache) put(sum [32]byte, piece []byte) {
	if int64(len(piece)) > c.max {
		return
	}
	f, err := os.CreateTemp(c.dir, cacheTemp+"*")
	if err != nil {
		return
	}
	_, err = f.Write(piece)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Rename(f.Name(), c.name(sum)); err != nil {
		_ = os.Remove(f.Name())
		return
	}
	c.add(cached{sum, int64(len(piece))})
}
