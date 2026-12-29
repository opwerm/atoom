package seal

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"time"
)

// An item that does not prove its maker stays in the store until somebody removes it, and every pass and walk meets it again. The block
// keeps, in memory and bounded, what it has told the host and which bytes it found not to open, so that such items cost little.

// maxRemembered bounds each of the two maps of untrusted. A full one is emptied: a fact may then be told again, and a wrap asked of the
// key port again.
const maxRemembered = 4096

// found names a proven wrap that did not open: its key and the digest of the item's whole value.
type found struct {
	ref    keyRef
	digest [sha256.Size]byte
}

// untrusted is what the block remembers of untrusted wraps, each entry for one time to live of the cache.
type untrusted struct {
	mu         sync.Mutex
	told       map[keyRef]time.Time // when the host may be told of a key again
	toldPruned time.Time
	closed     map[found]time.Time // until when these bytes are not asked of the key port again
	pruned     time.Time
	makers     [sha256.Size]byte // the digest of the list of recipients as last seen
}

// prune drops the entries that have ended, at most once in each ttl, and empties a map that is still full. The caller holds the lock.
func prune[K comparable](m map[K]time.Time, last *time.Time, now time.Time, ttl time.Duration) {
	if now.Sub(*last) >= ttl {
		*last = now
		for k, until := range m {
			if !now.Before(until) {
				delete(m, k)
			}
		}
	}
	if len(m) >= maxRemembered {
		clear(m)
	}
}

// tellUntrusted tells the host of an untrusted wrap, at most once for a key in each time to live of the cache.
func (b *Block) tellUntrusted(ctx context.Context, ref keyRef) {
	u, now := &b.untrusted, b.opts.Now()
	u.mu.Lock()
	if until, told := u.told[ref]; told && now.Before(until) {
		u.mu.Unlock()
		return
	}
	prune(u.told, &u.toldPruned, now, b.opts.CacheTTL)
	u.told[ref] = now.Add(b.opts.CacheTTL)
	u.mu.Unlock()
	b.observe(ctx, Event{Action: EventUntrusted, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Recipient: b.recipient})
}

// didNotOpen says whether these bytes of a wrap were found, within the last time to live, not to open under a maker that was known.
func (b *Block) didNotOpen(f found) bool {
	u := &b.untrusted
	u.mu.Lock()
	defer u.mu.Unlock()
	until, ok := u.closed[f]
	return ok && b.opts.Now().Before(until)
}

// rememberClosed keeps that a wrap did not open. It is only for an answer of the cipher: a port that failed, or a maker that was not
// known, may answer otherwise at the next call.
func (b *Block) rememberClosed(f found) {
	u, now := &b.untrusted, b.opts.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	prune(u.closed, &u.pruned, now, b.opts.CacheTTL)
	u.closed[f] = now.Add(b.opts.CacheTTL)
}

// sawRecipients forgets which wraps did not open when the host's list of recipients is another than the last one seen.
func (b *Block) sawRecipients(listed []*ecdh.PublicKey) {
	labels := make([]string, 0, len(listed))
	for _, k := range listed {
		if k != nil {
			labels = append(labels, recipientLabel(k))
		}
	}
	slices.Sort(labels)
	digest := sha256.Sum256([]byte(strings.Join(slices.Compact(labels), "/")))
	u := &b.untrusted
	u.mu.Lock()
	defer u.mu.Unlock()
	if digest != u.makers {
		u.makers = digest
		clear(u.closed)
	}
}

// forgetClosed forgets which wraps did not open (Forget, Close).
func (b *Block) forgetClosed() {
	u := &b.untrusted
	u.mu.Lock()
	defer u.mu.Unlock()
	clear(u.closed)
}
