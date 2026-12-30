package seal

import (
	"context"
	"time"
)

// SetAfterGet sets the seam of SignWrapped between the cache lookup and the use of the entry: a test makes a Forget or an Erase happen
// exactly there.
func (b *Block) SetAfterGet(f func()) { b.afterGet = f }

// SetAfterEpoch sets the seam of SignWrapped between the read of the wipe epoch and the check of the set of the revoked: a test makes a
// RevokeWrapped happen exactly there, which pins the order the two are read in.
func (b *Block) SetAfterEpoch(f func()) { b.afterEpoch = f }

// SetBetweenRevoke sets the seam of RevokeWrapped between the put in the set of the revoked and the move of the wipe epoch: a test makes
// a SignWrapped happen exactly there, which pins the order the two are written in.
func (b *Block) SetBetweenRevoke(f func()) { b.betweenRevoke = f }

// Sweep runs one pass of the sweeper now, in the sweeper's goroutine, and returns when it is done: a test moves the block's clock on and
// calls it in place of waiting for the tick. After Close it does nothing.
func (b *Block) Sweep() {
	done := make(chan struct{})
	select {
	case b.sweeper.kick <- done:
		<-done
	case <-b.sweeper.done:
	}
}

// SweeperDone is closed when the block's sweeper has ended. It does not hold the block: a test drops the block and waits on it.
func SweeperDone(b *Block) <-chan struct{} { return b.sweeper.done }

// DropCachedKey takes one data key out of the cache and leaves the current generation of its line: the state of a cache whose entry ended
// before the generation did.
func (b *Block) DropCachedKey(scope, purpose string, generation uint32) {
	b.cache.drop(keyRef{scope: scope, purpose: purpose, generation: generation, proven: b.proven()})
}

// ForgetGeneration forgets the current generation of a line and keeps its keys: the state of a cache whose current generation ended
// before its keys did.
func (b *Block) ForgetGeneration(scope, purpose string) {
	b.cache.forgetGeneration(line{scope: scope, purpose: purpose, proven: b.proven()})
}

// SetBound sets the most one open or one make takes, before the block's first call.
func (b *Block) SetBound(d time.Duration) { b.bound = d }

// CachedKeys is the number of opened data keys the cache holds.
func (b *Block) CachedKeys() int {
	b.cache.mu.Lock()
	defer b.cache.mu.Unlock()
	return len(b.cache.m)
}

// CachedMark says whether the data key of a scope, purpose and generation is in the cache, and the compromised mark its entry holds.
func (b *Block) CachedMark(scope, purpose string, generation uint32) (cached, compromised bool) {
	b.cache.mu.Lock()
	defer b.cache.mu.Unlock()
	e := b.cache.m[keyRef{scope: scope, purpose: purpose, generation: generation}]
	if e == nil {
		return false, false
	}
	return true, e.compromised
}

// CachedPairs is the number of opened wrapped pairs the cache holds.
func (b *Block) CachedPairs() int {
	b.pairs.mu.Lock()
	defer b.pairs.mu.Unlock()
	return len(b.pairs.m)
}

// RevokedCount is the number of pairs in the set of the revoked, expired ones that nothing has removed yet included.
func (b *Block) RevokedCount() int {
	b.revokeMu.Lock()
	defer b.revokeMu.Unlock()
	return len(b.revoked)
}

// KeepClosed sets the most entries of the memory of what did not open, before the block's first call.
func (b *Block) KeepClosed(n int) { b.untrusted.keep = n }

// ClosedCount is the number of items that are remembered as not opening.
func (b *Block) ClosedCount() int {
	b.untrusted.mu.Lock()
	defer b.untrusted.mu.Unlock()
	return len(b.untrusted.closed)
}

// Plant makes generation g of a line as an instance would, whatever is below it: the state that another instance left.
func (b *Block) Plant(scope, purpose string, g uint32) error {
	_, err := b.makeLocked(context.Background(), keyRef{scope: scope, purpose: purpose, generation: g, proven: b.proven()})
	return err
}
