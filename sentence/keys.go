package sentence

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"regexp"
	"sync"
	"time"
)

var keyForm = regexp.MustCompile(`\A[A-Za-z0-9_./:-]{1,128}\z`)

// ValidKey says that s is an idempotency key: 1 to 128 characters of ASCII letters, digits and "-_./:".
func ValidKey(s string) bool { return keyForm.MatchString(s) }

// Hasher makes keyed hashes with a random key of this process, so that what is remembered about a recipient or a request cannot be
// matched against a list of guesses from outside the process.
type Hasher struct{ key [32]byte }

// NewHasher draws a key.
func NewHasher() *Hasher {
	h := &Hasher{}
	_, _ = rand.Read(h.key[:]) // never fails (crypto/rand)
	return h
}

// Sum is the hash of the parts, each with its length, so that no two lists of parts hash alike.
func (h *Hasher) Sum(parts ...string) [32]byte {
	m := hmac.New(sha256.New, h.key[:])
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		m.Write(n[:])
		m.Write([]byte(p))
	}
	return [32]byte(m.Sum(nil))
}

type memKey struct{ caller, key string }

type entry[T any] struct {
	digest [32]byte
	done   chan struct{} // closed when the first call ended
	kept   bool          // its answer is remembered
	value  T
	until  time.Time
	seq    uint64
}

// Memory remembers the first answer of a caller's idempotency key, in memory. It holds at most PerCaller keys of one caller; the
// oldest remembered one goes first.
type Memory[T any] struct {
	PerCaller int

	mu      sync.Mutex
	entries map[memKey]*entry[T]
	count   map[string]int
	seq     uint64
}

// Lookup is what [Memory.Begin] found.
type Lookup int

const (
	// Mine means: the key is new. The caller does the work and ends with keep or drop.
	Mine Lookup = iota
	// Repeat means: the key has a remembered answer for the same request.
	Repeat
	// Conflict means: the key stands for another request.
	Conflict
)

// Claim is a key that one call holds: it ends with Keep or with Drop, once.
type Claim[T any] struct {
	m     *Memory[T]
	k     memKey
	e     *entry[T]
	ended bool
}

// Keep remembers the answer until the time given.
func (c *Claim[T]) Keep(value T, until time.Time) {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	if !c.ended {
		c.ended = true
		c.e.value, c.e.until, c.e.kept = value, until, true
		close(c.e.done)
	}
}

// Drop forgets the key: the next call with it does the work again. After Keep it does nothing, so it can be deferred.
func (c *Claim[T]) Drop() {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	if !c.ended {
		c.ended = true
		c.m.remove(c.k)
		close(c.e.done)
	}
}

// Begin looks a key up. A call that finds the key in another call's hands waits for it, within ctx, whose error it then returns.
func (m *Memory[T]) Begin(ctx context.Context, now time.Time, caller, key string, digest [32]byte) (Lookup, T, *Claim[T], error) {
	var zero T
	k := memKey{caller, key}
	for {
		m.mu.Lock()
		if m.entries == nil {
			m.entries, m.count = map[memKey]*entry[T]{}, map[string]int{}
		}
		e := m.entries[k]
		if e != nil && e.kept && !now.Before(e.until) {
			m.remove(k)
			e = nil
		}
		if e == nil {
			if m.PerCaller > 0 && m.count[caller] >= m.PerCaller {
				m.evict(now, caller)
			}
			m.seq++
			e = &entry[T]{digest: digest, done: make(chan struct{}), seq: m.seq}
			m.entries[k] = e
			m.count[caller]++
			m.mu.Unlock()
			return Mine, zero, &Claim[T]{m: m, k: k, e: e}, nil
		}
		switch {
		case e.digest != digest:
			m.mu.Unlock()
			return Conflict, zero, nil, nil
		case e.kept:
			v := e.value
			m.mu.Unlock()
			return Repeat, v, nil, nil
		}
		done := e.done
		m.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return Mine, zero, nil, ctx.Err()
		}
	}
}

// remove forgets one key; m.mu is held.
func (m *Memory[T]) remove(k memKey) {
	if _, ok := m.entries[k]; !ok {
		return
	}
	delete(m.entries, k)
	if m.count[k.caller]--; m.count[k.caller] <= 0 {
		delete(m.count, k.caller)
	}
}

// evict drops the expired keys of a caller, or else its oldest remembered one; m.mu is held. A key in a call's hands stays.
func (m *Memory[T]) evict(now time.Time, caller string) {
	var oldest memKey
	var seq uint64
	removed := false
	for k, e := range m.entries {
		if k.caller != caller || !e.kept {
			continue
		}
		if !now.Before(e.until) {
			m.remove(k)
			removed = true
			continue
		}
		if seq == 0 || e.seq < seq {
			oldest, seq = k, e.seq
		}
	}
	if !removed && seq != 0 {
		m.remove(oldest)
	}
}
