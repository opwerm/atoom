//go:build linux

package child

import (
	"sync/atomic"

	"github.com/tetratelabs/wazero/experimental"
	"golang.org/x/sys/unix"
)

// memory is the linear memory of the WebAssembly module: an address range of max bytes that is reserved once, of which only the part
// in use may be touched. It is what bounds the memory of PDFium: a growth past max is refused, and remembered.
type memory struct {
	max       uint64
	exhausted *atomic.Bool
	b         []byte
	committed uint64
}

// allocator makes memories of at most max bytes. exhausted is set when one could not grow as PDFium asked.
func allocator(limit uint64, exhausted *atomic.Bool) experimental.MemoryAllocator {
	return experimental.MemoryAllocatorFunc(func(_, declared uint64) experimental.LinearMemory {
		m := &memory{max: min(limit, declared), exhausted: exhausted}
		b, err := unix.Mmap(-1, 0, int(m.max), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON) //nolint:gosec // at most 4 GiB
		if err != nil {
			panic("child: cannot reserve the memory of the module")
		}
		m.b = b
		return m
	})
}

// Reallocate gives the first size bytes, or nil when there are not so many.
func (m *memory) Reallocate(size uint64) []byte {
	if size > m.max {
		m.exhausted.Store(true)
		return nil
	}
	if size > m.committed {
		if err := unix.Mprotect(m.b[m.committed:size], unix.PROT_READ|unix.PROT_WRITE); err != nil {
			m.exhausted.Store(true) // the data limit of the process, or the kernel
			return nil
		}
		m.committed = size
	}
	return m.b[:size]
}

// Free gives the range back.
func (m *memory) Free() { _ = unix.Munmap(m.b) }
