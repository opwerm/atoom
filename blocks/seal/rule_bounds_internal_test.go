package seal

import (
	"crypto/sha256"
	"encoding/binary"
	"runtime"
	"testing"
	"time"
)

// The memory of what did not open holds maxClosed entries, and a full one makes room by dropping a few, not all.
func TestTheMemoryOfWhatDidNotOpenDropsAFew(t *testing.T) {
	b := &Block{}
	b.opts.Now, b.opts.CacheTTL = time.Now, time.Hour
	b.untrusted.closed = map[found]time.Time{}
	name := func(i int) found {
		var d [sha256.Size]byte
		binary.BigEndian.PutUint64(d[:], uint64(i))                                           //nolint:gosec // a small count
		return found{ref: keyRef{scope: "s", purpose: "p", generation: uint32(i)}, digest: d} //nolint:gosec // a small count
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := range maxClosed {
		b.rememberClosed(name(i), forever)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("%d entries: %d bytes", maxClosed, int64(after.HeapAlloc)-int64(before.HeapAlloc)) //nolint:gosec // the size of a test's heap
	if n := len(b.untrusted.closed); n != maxClosed {
		t.Fatalf("%d are remembered", n)
	}
	b.rememberClosed(name(0), forever) // one that is there makes no room
	if n := len(b.untrusted.closed); n != maxClosed {
		t.Fatalf("%d are remembered", n)
	}
	for i := maxClosed; i < 2*maxClosed; i++ {
		b.rememberClosed(name(i), forever)
		if n := len(b.untrusted.closed); n > maxClosed || n < maxClosed*9/10 {
			t.Fatalf("after %d: %d are remembered", i, n)
		}
	}
}
