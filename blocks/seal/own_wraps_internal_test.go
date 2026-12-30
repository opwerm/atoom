package seal

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
)

// watched runs a step while a make of ref is under way, and says whether that make was told not to keep its key.
func (b *Block) watched(ref keyRef, step func()) (stale bool) {
	underway := &atomic.Bool{}
	b.flightMu.Lock()
	b.makes[ref] = underway
	b.flightMu.Unlock()
	defer func() {
		b.flightMu.Lock()
		delete(b.makes, ref)
		b.flightMu.Unlock()
		stale = underway.Load()
	}()
	step()
	return false
}

// HeldKey asks, as a make does, whether the cached key of a generation counts as made (cachedHeld). It also says whether a make of that
// generation under way at the time was told not to keep its key.
func (b *Block) HeldKey(ctx context.Context, scope, purpose string, generation uint32) (held, stale bool, err error) {
	ref := keyRef{scope: scope, purpose: purpose, generation: generation, proven: b.proven()}
	stale = b.watched(ref, func() {
		var e *entry
		e, err = b.cachedHeld(ctx, ref)
		held = e != nil
	})
	return held, stale, err
}

// ReadCurrent reads the current generation of a line, and says whether a make of generation under way at the time was told not to keep
// its key.
func (b *Block) ReadCurrent(ctx context.Context, scope, purpose string, generation uint32) (current uint32, stale bool, err error) {
	ref := keyRef{scope: scope, purpose: purpose, generation: generation, proven: b.proven()}
	b.cache.forgetGeneration(ref.line())
	stale = b.watched(ref, func() { current, err = b.current(ctx, ref.line()) })
	return current, stale, err
}

// ReadPastTheCache puts generation old in the cache of a line, as another call that listed before a rotation does, and reads the line as
// a call that moves it does.
func (b *Block) ReadPastTheCache(ctx context.Context, scope, purpose string, old uint32) (uint32, error) {
	l := line{scope: scope, purpose: purpose, proven: b.proven()}
	b.cache.forgetGeneration(l)
	b.cache.setGeneration(l, old)
	return b.listed(ctx, l)
}

// What the process has taken is kept for every line: there is no limit at which a line is forgotten.
func TestOwnWrapsTakenHasNoLimit(t *testing.T) {
	m := newMemory()
	const lines = maxRemembered * 3
	for i := range lines {
		m.take(line{scope: strconv.Itoa(i), purpose: "p"}, 2)
	}
	if g, ok := m.takenOf(line{scope: "0", purpose: "p"}); !ok || g != 2 || len(m.taken) != lines {
		t.Fatalf("%d lines, the first %d %v", len(m.taken), g, ok)
	}
}
