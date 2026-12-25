//go:build linux

package child

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klippa-app/go-pdfium/requests"
	"github.com/tetratelabs/wazero/experimental"

	"atoom.id/convert/pdf/internal/pdftest"
)

// seen is a memory that notes a growth that was refused, and one that worked after it.
type seen struct {
	experimental.LinearMemory
	refused, after *int
}

func (s seen) Reallocate(size uint64) []byte {
	b := s.LinearMemory.Reallocate(size)
	switch {
	case b == nil:
		*s.refused++
	case *s.refused > 0:
		*s.after++
	}
	return b
}

// The driver takes any refused growth for a file that does not fit. That holds only while the module does not try a smaller
// growth after a refused one, as a module that asks for more than it needs would. A new module that does fails this test.
func TestARefusedGrowthIsNotTriedSmaller(t *testing.T) {
	cache := t.TempDir()
	for _, characters := range []int{900_000, 1_100_000, 2_000_000} {
		var exhausted atomic.Bool
		var refused, after int
		limited := allocator(256<<20, &exhausted)
		inst, err := start(Config{Cache: cache}, experimental.MemoryAllocatorFunc(func(c, m uint64) experimental.LinearMemory {
			return seen{limited.Allocate(c, m), &refused, &after}
		}))
		if err != nil {
			t.Fatal(err)
		}
		data := pdftest.Text(strings.Repeat("abcd ", characters/5))
		doc, err := inst.OpenDocument(&requests.OpenDocument{File: &data})
		if err == nil {
			_, _, err = page(inst, &annotations{inst: inst, doc: doc.Document}, requests.FPDF_LoadPage{Document: doc.Document}, 16<<20)
		}
		if after != 0 {
			t.Errorf("%d characters: %d growths worked after %d were refused", characters, after, refused)
		}
		if (err != nil) != exhausted.Load() {
			t.Errorf("%d characters: error %v, a growth was refused: %v", characters, err, exhausted.Load())
		}
		t.Logf("%d characters: %d refused, error %v", characters, refused, err != nil)
	}
}
