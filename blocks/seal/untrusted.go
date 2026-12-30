package seal

import (
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"time"
)

// An item that is untrusted (a wrap that does not prove its maker, or a data key under the root that does not open) stays in the store
// until somebody removes it, and every pass and walk meets it again. The block keeps, in memory and bounded, what it has told the host
// and which bytes it found not to open, so that such items cost little.

const (
	// maxRemembered bounds each of the maps of what was told. A full one is emptied: a fact may then be told again.
	maxRemembered = 4096
	// maxClosed bounds the memory of what did not open. A full one makes room by dropping dropClosed entries, no more: a dropped item is
	// asked of the key port again.
	maxClosed  = 16384
	dropClosed = 64
)

// warning names a warning about a line, for the limit on how often it is told.
type warning struct {
	line   line
	reason string
}

// warnLine tells a warning about a line, at most once for the line and the reason in each time to live of the cache.
func (b *Block) warnLine(ctx context.Context, l line, g uint32, reason string) {
	u, now, w := &b.untrusted, b.opts.Now(), warning{line: l, reason: reason}
	u.mu.Lock()
	if until, told := u.warned[w]; told && now.Before(until) {
		u.mu.Unlock()
		return
	}
	prune(u.warned, &u.warnedPruned, now, b.opts.CacheTTL)
	u.warned[w] = now.Add(b.opts.CacheTTL)
	u.mu.Unlock()
	b.observe(ctx, Event{Action: EventWarning, Purpose: l.purpose, Scope: l.scope, Generation: g, Reason: reason})
}

// found names a proven wrap or a data key under the root that did not open: its key and the digest of the item's whole value.
type found struct {
	ref    keyRef
	digest [sha256.Size]byte
}

// untrusted is what the block remembers of untrusted items: what it told for one time to live of the cache, what did not open for the
// time that rememberClosed is given.
type untrusted struct {
	mu         sync.Mutex
	told       map[keyRef]time.Time // when the host may be told of a key again
	toldPruned time.Time
	// warned is when a warning about a line may be told again.
	warned       map[warning]time.Time
	warnedPruned time.Time
	closed       map[found]time.Time // until when these bytes are not asked of the key port again
	pruned       time.Time
	keep         int               // the most entries of closed: maxClosed when 0 (a test sets less)
	makers       [sha256.Size]byte // the digest of the list of recipients as last seen
}

// expire drops the entries that have ended, at most once in each ttl. The caller holds the lock.
func expire[K comparable](m map[K]time.Time, last *time.Time, now time.Time, ttl time.Duration) {
	if now.Sub(*last) >= ttl {
		*last = now
		for k, until := range m {
			if !now.Before(until) {
				delete(m, k)
			}
		}
	}
}

// prune is expire, and empties a map that is still full. The caller holds the lock.
func prune[K comparable](m map[K]time.Time, last *time.Time, now time.Time, ttl time.Duration) {
	expire(m, last, now, ttl)
	if len(m) >= maxRemembered {
		clear(m)
	}
}

// tellUntrusted tells the host of an untrusted wrap or data key, at most once for a key in each time to live of the cache.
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

// didNotOpen says whether these bytes of a wrap were found not to open under a maker that was known, or these of a data key under the
// root not to open under the root, and are still remembered.
func (b *Block) didNotOpen(f found) bool {
	u := &b.untrusted
	u.mu.Lock()
	defer u.mu.Unlock()
	until, ok := u.closed[f]
	return ok && b.opts.Now().Before(until)
}

// rememberClosed keeps for ttl that an item, a wrap or a data key under the root, did not open. It is only for an answer of the cipher
// or of the root: a port that failed, or a maker that was not known, may answer otherwise at the next call.
func (b *Block) rememberClosed(f found, ttl time.Duration) {
	u, now := &b.untrusted, b.opts.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	expire(u.closed, &u.pruned, now, b.opts.CacheTTL)
	if _, ok := u.closed[f]; !ok && len(u.closed) >= cmp.Or(u.keep, maxClosed) {
		dropped := 0
		for k := range u.closed {
			delete(u.closed, k)
			if dropped++; dropped == dropClosed {
				break
			}
		}
	}
	u.closed[f] = now.Add(ttl)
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

// forgetClosed forgets which wraps and data keys under the root did not open (Forget, Close).
func (b *Block) forgetClosed() {
	u := &b.untrusted
	u.mu.Lock()
	defer u.mu.Unlock()
	clear(u.closed)
}
