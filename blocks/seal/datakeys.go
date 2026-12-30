package seal

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/wrap"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
)

// errNoKey says there is no wrap of the data key at all: the key was never made, or it was erased.
var errNoKey = errors.New("seal: no such data key")

// errNotWrapped says the data key exists and no wrap of it is for this instance yet: another instance made it and no Rewrap has wrapped
// it for this one. A new key is never made then, because it would lose the create race at best and split the scope's data across two
// keys at worst.
var errNotWrapped = errors.New("seal: the data key has no wrap for this instance yet")

// errNoSelf says this instance is not among the recipients, so a key it made would be lost with its cache entry.
var errNoSelf = errors.New("seal: this instance's wrapping key is not among the recipients")

// errNoList says a pass was asked to remove the wraps of recipients that are not listed, and the host gave the block no list to match them
// to: with none, the recipients are this instance alone and every other wrap would go.
var errNoList = errors.New("seal: no list of recipients to match the wraps to")

// errKeyPort is a call to the key port that failed.
var errKeyPort = errors.New("seal: the key port failed")

// errKeyStale says a Forget, an Erase, a drop of a Rewrap, a mark or a Close came while the data key was being opened or made: it is not
// kept. A call opens the key again; one that a drop overtakes on every attempt is refused (unavailable, reason stale).
var errKeyStale = errors.New("seal: the data key was dropped while it was being opened")

// errNotKept says a make found or wrote the wraps of its key, and a drop overtook it before the key was put: the key is in the store as
// the make read or wrote it, and not in the cache. A call goes round again (it is an errKeyStale); a rotation takes the generation as made.
var errNotKept = fmt.Errorf("%w: the key was made and not kept", errKeyStale)

// errEraseBusy says the wraps of a line kept coming back while it was erased (another instance made the key again, or wrote wraps, at
// every pass): the caller is told the store did not answer, and may erase again.
var errEraseBusy = fmt.Errorf("%w: the wraps of a line kept coming back while it was erased", errStore)

// errWrapBusy says the wraps of a key kept changing under the writes of a Rewrap pass.
var errWrapBusy = fmt.Errorf("%w: the wraps of a key kept changing while they were written", errStore)

// openTimeout bounds one open of a key, and one make of a key: the calls of the store and of the key port. A stuck driver ends the work
// with this, and not the callers one by one.
const openTimeout = 20 * time.Second

// errOwnTimeout is the cause of a context that the block's own bound ended, not the caller's.
var errOwnTimeout = errors.New("seal: the key store did not answer in time")

// errListTimeout says that the host's list of recipients did not answer within the block's own bound.
var errListTimeout = errors.New("seal: the list of recipients did not answer in time")

// askRecipients asks the host for its list of recipients (Options.Recipients, which is set). When it is the block's own bound that ends
// the wait, the error is the block's and not a deadline, which would read as the caller's own.
func (b *Block) askRecipients(ctx context.Context) ([]*ecdh.PublicKey, error) {
	keys, err := b.opts.Recipients(ctx)
	switch {
	case err != nil && errors.Is(context.Cause(ctx), errOwnTimeout):
		return nil, errListTimeout
	case err != nil:
		return nil, fmt.Errorf("seal: the recipients: %w", err)
	}
	b.sawRecipients(keys)
	return keys, nil
}

// lineLocks holds one lock for each line that somebody is making a key of. The lock is a channel, so that a wait for it ends with the
// waiter's context; a line that nobody holds or waits for has no entry.
type lineLocks struct {
	mu sync.Mutex
	m  map[line]*lineLock
}

type lineLock struct {
	held  chan struct{}
	users int
}

// lock takes the lock of a line and returns its unlock, or the context's error.
func (l *lineLocks) lock(ctx context.Context, k line) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.m == nil {
		l.m = map[line]*lineLock{}
	}
	e := l.m[k]
	if e == nil {
		e = &lineLock{held: make(chan struct{}, 1)}
		l.m[k] = e
	}
	e.users++
	l.mu.Unlock()
	leave := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if e.users--; e.users == 0 {
			delete(l.m, k)
		}
	}
	select {
	case e.held <- struct{}{}:
		return func() { <-e.held; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// eraseAttempts bounds the passes of list and delete that an Erase makes over one line before it gives up.
const eraseAttempts = 8

// wrapAttempts bounds the guarded writes of one key's missing wraps in a Rewrap pass, when other instances write some of them first.
const wrapAttempts = 4

// flight is one open of a key that is under way: the callers that want the same key wait for it.
type flight struct {
	done  chan struct{}
	entry *entry
	err   error
	// stale is set by a Forget, an Erase of its line, a drop of a Rewrap, a mark of its generation or a Close while the open is under
	// way: the key is then not kept (staleKeys).
	stale atomic.Bool
}

// staleKeys marks the opens and the makes of data keys that are under way and match, so that none of them keeps its key. Every drop of
// the data-key cache calls it first. An open (openShared) or a make registers itself under flightMu before it reads the store, and every
// drop changes the store (an Erase's deletes, a mark) or reads it (a Rewrap's listing) before it calls this: a drop that came before the
// registration is seen in what the open or the make reads, and one that comes after finds it here. The mark is set before the drop, and
// the cache checks it under the lock that the drop takes (cache.put), so a key read before the drop is either dropped after it is put, or
// never put. Only the keys that match are marked: a drop of one line does not disturb an open or a make of another.
func (b *Block) staleKeys(match func(keyRef) bool) {
	b.flightMu.Lock()
	defer b.flightMu.Unlock()
	for ref, f := range b.flights {
		if match(ref) {
			f.stale.Store(true)
		}
	}
	for ref, m := range b.makes {
		if match(ref) {
			m.Store(true)
		}
	}
}

func (b *Block) wrapContext(ref keyRef, recipient string) wrap.Context {
	domain := b.opts.WrapDomain
	if ref.proven {
		domain = b.opts.ProvenWrapDomain
	}
	return wrap.Context{
		Domain: domain, Installation: b.opts.Installation, Scope: scopePart(ref.scope),
		Purpose: ref.purpose, Generation: ref.generation, Recipient: recipient,
	}
}

// withKey runs fn with the data key of ref, opened from this instance's wrap and cached. With create, a key that has no wrap at all is
// made first. The bytes are valid only during fn.
func (b *Block) withKey(ctx context.Context, ref keyRef, create bool, fn func(key []byte) error) error {
	return b.withKeyMarked(ctx, ref, create, func(key []byte, _ bool) error { return fn(key) })
}

// withKeyMarked is withKey with the generation's compromised mark, as read when the key entered the cache.
func (b *Block) withKeyMarked(ctx context.Context, ref keyRef, create bool, fn func(key []byte, compromised bool) error) error {
	return b.withEntry(ctx, ref, create, func(key []byte, compromised bool, _ []byte) error { return fn(key, compromised) })
}

// withEntry is withKeyMarked with the identity of the wrap that the key was opened from (entry.from).
func (b *Block) withEntry(ctx context.Context, ref keyRef, create bool, fn func(key []byte, compromised bool, from []byte) error) error {
	last := errNotWrapped
	for range 3 {
		e := b.cache.get(ref)
		if e == nil {
			var err error
			e, err = b.openShared(ctx, ref)
			if errors.Is(err, errNoKey) && create {
				e, err = b.make(ctx, ref)
			}
			if errors.Is(err, errKeyStale) {
				// A drop overtook the open: go round again and read the store as the drop left it. After an Erase the key is gone, so an
				// open is refused and a seal that may make a key makes a new one.
				last = err
				continue
			}
			if err != nil {
				return err
			}
		}
		if used, err := e.use(fn); used {
			return err
		}
		// The entry was wiped between get and use (it expired, or was dropped): load it again.
	}
	return last
}

// openShared opens the key of ref from this instance's wrap, once for all the callers that ask for it at the same time. The work runs in
// a goroutine of its own, on the first caller's context without its cancellation (its values, the correlation id among them, stay) and
// under openTimeout, so a caller that goes away does not fail the others. Every caller waits for the open or for its own context. The
// flight is registered before it reads the store, so a drop that lands while it runs marks it (staleKeys).
func (b *Block) openShared(ctx context.Context, ref keyRef) (*entry, error) {
	b.flightMu.Lock()
	f, ok := b.flights[ref]
	if !ok {
		f = &flight{done: make(chan struct{})}
		b.flights[ref] = f
		go b.runFlight(context.WithoutCancel(ctx), ref, f)
	}
	b.flightMu.Unlock()
	select {
	case <-f.done:
		return f.entry, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Block) runFlight(ctx context.Context, ref keyRef, f *flight) {
	defer func() {
		if r := recover(); r != nil {
			f.entry, f.err = nil, fmt.Errorf("seal: opening a data key panicked (%T)", r)
		}
		b.flightMu.Lock()
		delete(b.flights, ref)
		b.flightMu.Unlock()
		close(f.done)
	}()
	ctx, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	key, from, err := b.openOwn(ctx, ref)
	if err != nil {
		f.err = err
		return
	}
	f.entry, f.err = b.putOpened(ctx, ref, key, from, f.stale.Load)
}

// putOpened reads the generation's mark and caches an opened key with it: the mark is read each time the cache refills. A mark that
// cannot be read keeps the key out of the cache, failing closed. A key that a drop overtook (stale) is zeroed and not kept: errKeyStale.
func (b *Block) putOpened(ctx context.Context, ref keyRef, key, from []byte, stale func() bool) (*entry, error) {
	compromised, err := b.readMark(ctx, ref)
	if err != nil {
		clear(key)
		return nil, err
	}
	e := b.cache.put(ref, key, from, compromised, stale)
	if e == nil {
		return nil, errKeyStale
	}
	return e, nil
}

// wrapID is the identity of a wrap: a digest of the whole item as decoded. Every wrap has an ephemeral key of its own, so two wraps of one
// recipient at one generation (a key erased and made again) differ in it even when the store gives them the same version; and an item
// that differs in any field is not the wrap a key was opened from. It is nil for an item that cannot be encoded, which equals no wrap's.
func wrapID(w *sealv1alpha1.DataKeyWrap) []byte {
	v, err := proto.MarshalOptions{Deterministic: true}.Marshal(w)
	if err != nil {
		return nil
	}
	d := sha256.Sum256(v)
	return d[:]
}

// cachedHeld returns the cached entry of ref when the item it was opened from is in the store now: this instance's wrap of the key, or
// under the root the stored data key. A cached key whose item is gone or is another is dropped, and nil is returned. A read that fails is
// an error, and leaves the cache as it is.
func (b *Block) cachedHeld(ctx context.Context, ref keyRef) (*entry, error) {
	e := b.cache.get(ref)
	if e == nil {
		return nil, nil
	}
	now, err := b.storedID(ctx, ref)
	if err != nil {
		return nil, err
	}
	if now != nil && bytes.Equal(now, e.from) {
		return e, nil
	}
	b.staleKeys(func(r keyRef) bool { return r == ref })
	b.cache.discard(ref) // nothing here waits for a call that is using the key: a caller may hold the line's lock
	return nil, nil
}

// storedID is the identity (entry.from) of the item of ref that the store holds now, or nil when there is none.
func (b *Block) storedID(ctx context.Context, ref keyRef) ([]byte, error) {
	if b.underRoot() {
		return b.rootItemID(ctx, ref)
	}
	item, found, err := b.getWrap(ctx, ref, b.recipient)
	if err != nil || !found {
		return nil, err
	}
	return wrapID(item.wrap), nil
}

// openOwn reads this instance's wrap of ref and opens it, and returns the wrap's identity (wrapID) with the key: errNoKey when there is
// no wrap of the key at all, errNotWrapped when there are wraps and none is this instance's, errUntrusted (told to the host) when a
// proven wrap does not prove its maker.
func (b *Block) openOwn(ctx context.Context, ref keyRef) (key, from []byte, err error) {
	if b.underRoot() {
		return b.openRoot(ctx, ref)
	}
	item, found, err := b.getWrap(ctx, ref, b.recipient)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		// The listing is read after the Get, so a key that another caller made in between shows up here, its wrap for this instance
		// included: open that one rather than answer that there is none.
		others, err := b.listWraps(ctx, ref.proven, b.linePrefix(ref.line()))
		if err != nil {
			return nil, nil, err
		}
		notWrapped := false
		for _, o := range others {
			if o.ref != ref {
				continue
			}
			if o.recipient == b.recipient {
				item = o
				break
			}
			notWrapped = true
		}
		switch {
		case item.wrap != nil:
		case notWrapped:
			return nil, nil, errNotWrapped
		default:
			return nil, nil, errNoKey
		}
	}
	w := item.wrap
	if ref.proven {
		key, err = b.unwrapProven(ctx, ref, item)
		if errors.Is(err, errUntrusted) {
			b.tellUntrusted(ctx, ref)
		}
	} else {
		key, err = b.unwrap(ctx, ref, w)
	}
	if err != nil {
		return nil, nil, err
	}
	return key, wrapID(w), nil
}

// unwrap opens a wrap of the first form addressed to this instance: the key port does the ECDH with the wrapping key, the block derives the key-encryption
// key and unwraps. The shared secret is zeroed after use.
func (b *Block) unwrap(ctx context.Context, ref keyRef, w *sealv1alpha1.DataKeyWrap) ([]byte, error) {
	if w.GetPurpose() != ref.purpose || w.GetGeneration() != ref.generation || w.GetRecipient() != b.recipient {
		return nil, errors.New("seal: the wrap does not match its key")
	}
	if _, err := wrap.ParsePublic(w.GetEphemeralPublic()); err != nil {
		return nil, errors.New("seal: the wrap has a bad ephemeral key")
	}
	res, err := b.opts.Keys.Ecdh(ctx, connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: b.opts.WrappingPurpose, PeerPublic: w.GetEphemeralPublic()}))
	if err != nil {
		return nil, errKeyPort
	}
	secret := res.Msg.GetSharedSecret()
	defer clear(secret)
	key, err := wrap.Unwrap(b.wrapContext(ref, b.recipient), secret, w.GetWrappedKey())
	if err != nil {
		return nil, errors.New("seal: the wrap does not open")
	}
	return key, nil
}

// recipient is a wrapping public key with its label.
type recipient struct {
	label string
	pub   *ecdh.PublicKey
}

// recipients returns who a data key is wrapped for, this instance included, sorted by label and each once.
func (b *Block) recipients(ctx context.Context) ([]recipient, error) {
	if b.opts.Recipients == nil {
		return []recipient{{label: b.recipient, pub: b.wrapping}}, nil
	}
	keys, err := b.askRecipients(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []recipient
	for _, k := range keys {
		if k == nil {
			continue
		}
		l := recipientLabel(k)
		if seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, recipient{label: l, pub: k})
	}
	if !seen[b.recipient] {
		return nil, errNoSelf
	}
	return out, nil
}

// wrapFor wraps dataKey for one recipient. A proven wrap takes one ECDH of the key port: that of this instance's wrapping key with the
// recipient's, its own included.
func (b *Block) wrapFor(ctx context.Context, ref keyRef, r recipient, dataKey []byte) (wrapItem, error) {
	w := &sealv1alpha1.DataKeyWrap{Purpose: ref.purpose, Generation: ref.generation, Recipient: r.label}
	var err error
	if !ref.proven {
		w.EphemeralPublic, w.WrappedKey, err = wrap.Wrap(b.wrapContext(ref, r.label), r.pub, dataKey)
	} else {
		var zs []byte
		if zs, err = b.agree(ctx, r.pub.Bytes()); err != nil {
			return wrapItem{}, err
		}
		defer clear(zs)
		w.Maker = b.recipient
		parties := wrap.Parties{Maker: b.recipient, MakerPublic: b.wrapping, RecipientPublic: r.pub}
		w.EphemeralPublic, w.WrappedKey, err = wrap.MakeProven(b.wrapContext(ref, r.label), parties, zs, dataKey)
	}
	if err != nil {
		return wrapItem{}, err
	}
	return wrapItem{ref: ref, recipient: r.label, wrap: w}, nil
}

// make makes the data key of ref when no wrap of it exists, one maker of a line at a time: 32 random bytes from the operating system, wrapped for
// every recipient and written in one transaction of conditional creates. A create that loses means another instance made the key first:
// this one is discarded and the winner's is opened.
//
// The make is registered (b.makes) before it reads the store, as an open is, so that a drop of its key that lands while it runs marks it
// (staleKeys): the key is then not kept, and the make answers errNotKept, because the drop may have been an Erase that removed the wraps
// this make read or wrote.
func (b *Block) make(ctx context.Context, ref keyRef) (*entry, error) {
	unlock, err := b.makeLocks.lock(ctx, ref.line())
	if err != nil {
		return nil, err
	}
	defer unlock()
	return b.makeLocked(ctx, ref)
}

// makeLocked is make for a caller that holds the line's lock. It is bounded by the block's own time limit, as an open is. A cached key
// counts as made only while the store holds the item it came from (cachedHeld).
func (b *Block) makeLocked(ctx context.Context, ref keyRef) (*entry, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	// Before this make registers itself: the drop of a cached key that the store no longer holds marks what is under way, and not this make.
	if e, err := b.cachedHeld(ctx, ref); e != nil || err != nil {
		return e, err
	}
	stale := &atomic.Bool{}
	b.flightMu.Lock()
	b.makes[ref] = stale
	b.flightMu.Unlock()
	defer func() {
		b.flightMu.Lock()
		delete(b.makes, ref)
		b.flightMu.Unlock()
	}()
	kept := func(e *entry, err error) (*entry, error) {
		if errors.Is(err, errKeyStale) {
			return nil, errNotKept
		}
		return e, err
	}
	key, from, err := b.openOwn(ctx, ref)
	switch {
	case err == nil:
		return kept(b.putOpened(ctx, ref, key, from, stale.Load))
	case !errors.Is(err, errNoKey):
		return nil, err
	}
	// A number that is marked compromised gets no key. The mark is read after this make registered itself, so one that is written from
	// here on drops the key (staleKeys).
	marked, err := b.readMark(ctx, ref)
	if err != nil {
		return nil, err
	}
	if marked {
		return nil, errCompromised
	}
	if b.underRoot() {
		return kept(b.makeRoot(ctx, ref, stale.Load))
	}
	recips, err := b.recipients(ctx)
	if err != nil {
		return nil, err
	}
	key = make([]byte, wrap.DataKeyLen)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("seal: random: %w", err)
	}
	items := make([]wrapItem, 0, len(recips))
	for _, r := range recips {
		it, err := b.wrapFor(ctx, ref, r, key)
		if err != nil {
			clear(key)
			return nil, fmt.Errorf("seal: wrap: %w", err)
		}
		items = append(items, it)
	}
	switch err := b.createWraps(ctx, items); {
	case err == nil:
	case errors.Is(err, errTaken):
		clear(key)
		key, from, err := b.openOwn(ctx, ref) // errNotWrapped if the winner left this instance out
		if err != nil {
			return nil, err
		}
		return kept(b.putOpened(ctx, ref, key, from, stale.Load))
	default:
		clear(key)
		return nil, err
	}
	b.observe(ctx, Event{Action: EventMake, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Count: len(items)})
	from = nil
	for _, it := range items {
		if it.recipient == b.recipient {
			from = wrapID(it.wrap)
		}
		b.observe(ctx, Event{Action: EventWrap, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Recipient: it.recipient})
	}
	e := b.cache.put(ref, key, from, false, stale.Load) // not marked: the mark was read above, and no key is made at a marked number
	if e == nil {
		return nil, errNotKept
	}
	return e, nil
}

// current returns the current generation of a line, or 0 when it has none. In the first form it is the highest that has a wrap. Of
// proven wraps it is the one that currentProven finds, which may be one whose use is then refused. It is cached for the time to live.
func (b *Block) current(ctx context.Context, l line) (uint32, error) {
	if g, ok := b.cache.generation(l); ok {
		return g, nil
	}
	return b.readLine(ctx, l)
}

// listed reads the line from the store, not from the cache.
func (b *Block) listed(ctx context.Context, l line) (uint32, error) {
	b.cache.forgetGeneration(l)
	return b.readLine(ctx, l)
}

// readLine reads the current generation of a line from the store and caches it.
func (b *Block) readLine(ctx context.Context, l line) (uint32, error) {
	if l.proven {
		return b.currentProven(ctx, l)
	}
	if b.underRoot() {
		return b.currentRoot(ctx, l)
	}
	before := b.cache.seen(l)
	wraps, err := b.listWraps(ctx, l.proven, b.linePrefix(l))
	if err != nil {
		return 0, err
	}
	var g uint32
	for _, w := range wraps {
		g = max(g, w.ref.generation)
	}
	own := slices.ContainsFunc(wraps, func(w wrapItem) bool { return w.ref.generation == g && w.recipient == b.recipient })
	b.checkCurrent(ctx, l, before, g, own)
	if g > 0 {
		b.cache.setGeneration(l, g)
	}
	return g, nil
}

// highest is the highest generation of a line that has an item, whoever made it, read from the store: 0 for none.
func (b *Block) highest(ctx context.Context, l line) (uint32, error) {
	if b.underRoot() {
		_, gens, err := b.listRoot(ctx, l)
		if err != nil || len(gens) == 0 {
			return 0, err
		}
		return slices.Max(gens), nil
	}
	wraps, err := b.listWraps(ctx, l.proven, b.linePrefix(l))
	if err != nil {
		return 0, err
	}
	var g uint32
	for _, w := range wraps {
		g = max(g, w.ref.generation)
	}
	return g, nil
}

// raise moves a line whose current generation is below floor to floor: a new line to its first key, and a line with a lower generation
// past what the host's configuration names (Purpose.MinGeneration). It reads the line again, after it has read the highest generation
// held here, so that what another call did in between is either listed or not counted. A line with no generation, of which keys were
// held here, starts above them; without mayCreate (Decision.MayCreate) it gets no key: errNoKey.
func (b *Block) raise(ctx context.Context, l line, floor uint32, mayCreate bool) (uint32, error) {
	used := b.cache.used(l)
	g, err := b.listed(ctx, l)
	if err != nil || g >= floor {
		return g, err
	}
	if g > 0 {
		return b.moveTo(ctx, l, floor, used, "min_generation")
	}
	if !mayCreate {
		return 0, errNoKey
	}
	if used = b.held(l, used, floor); used > 0 {
		if floor, err = above(used, floor); err != nil {
			return 0, err
		}
	}
	n, err := b.makeAt(ctx, l, floor)
	if err != nil {
		return 0, err
	}
	b.cache.setGeneration(l, n)
	return n, nil
}

// firstFormReach is how far above the number asked for a held generation still counts in the first form.
const firstFormReach = 1024

// held is used, the highest generation held here, as it counts for a move of l to the number asked: in the first form it is 0 when it is
// more than firstFormReach above that number. Under the root, as of proven wraps, every held number counts: a data key opens only under
// its own number.
func (b *Block) held(l line, used, asked uint32) uint32 {
	if !l.proven && !b.underRoot() && used > asked && used-asked > firstFormReach {
		return 0
	}
	return used
}

// above is the number after generation g, at least floor. The highest number of a uint32 has none after it: errExhausted, never 0.
func above(g, floor uint32) (uint32, error) {
	if g == math.MaxUint32 {
		return 0, errExhausted
	}
	return max(g+1, floor), nil
}

// rotate makes the generation after the current one of a line, at least floor, or finds that another instance made it, and makes it the
// current one here.
func (b *Block) rotate(ctx context.Context, l line, floor uint32) (uint32, error) {
	used := b.cache.used(l) // before the line is read, as raise does
	// Another instance may have rotated since this one cached the generation: read the line again.
	g, err := b.listed(ctx, l)
	if b.underRoot() && errors.Is(err, errRootBlob) && !errors.Is(err, errRootSkipped) {
		// Nothing of the line opens: the rotation takes the first number that is free.
		g, err = 0, nil
	}
	if err != nil {
		return 0, err
	}
	// Under the root the current generation is the highest that opens, and a number above it that an item holds is passed over (makeAt).
	next, err := above(g, floor)
	if err != nil {
		return 0, err
	}
	return b.moveTo(ctx, l, next, used, "")
}

// rotateFrom moves a line past generation g: to the newest generation when another instance has already made one, or to the next number,
// which it makes. The seal limit and a compromised mark use it, so that two instances that meet the same limit make one generation, not
// two.
func (b *Block) rotateFrom(ctx context.Context, l line, g, floor uint32, reason string) (uint32, error) {
	used := b.cache.used(l) // before the line is read, as raise does
	cur, err := b.listed(ctx, l)
	if err != nil {
		return 0, err
	}
	if cur > g && cur >= floor {
		return cur, nil
	}
	next, err := above(g, floor)
	if err != nil {
		return 0, err
	}
	return b.moveTo(ctx, l, next, used, reason)
}

// moveTo makes the generation from of a line (makeAt), makes it the current one here and tells the rotation. It starts above used, the
// highest generation whose key this instance had held before the line was read.
func (b *Block) moveTo(ctx context.Context, l line, from, used uint32, reason string) (uint32, error) {
	if used = b.held(l, used, from); used >= from {
		next, err := above(used, from)
		if err != nil {
			return 0, err
		}
		from = next
	}
	g, err := b.makeAt(ctx, l, from)
	if err != nil {
		return 0, err
	}
	b.cache.setGeneration(l, g)
	b.observe(ctx, Event{Action: EventRotate, Purpose: l.purpose, Scope: l.scope, Generation: g, Reason: reason})
	return g, nil
}

// erase deletes every wrap of a scope and purpose, of both forms, every generation and every recipient, and every data key of it under
// the root, whichever the block keeps, with the counters and marks of its generations, and drops them from the cache. The opens that are
// under way are marked first, so that one that read a wrap before it went does not put its key after the drop.
func (b *Block) erase(ctx context.Context, scope, purpose string) (int, error) {
	forms := []line{{scope: scope, purpose: purpose}, {scope: scope, purpose: purpose, proven: true}}
	n := 0
	var err error
	for _, l := range forms {
		b.cache.expectErase(l)
		var c int
		c, err = b.eraseWraps(ctx, l)
		n += c
		if err == nil {
			err = b.deleteLineState(ctx, l, "count", "mark")
		}
		if err != nil {
			break
		}
	}
	if err == nil {
		var c int
		c, err = b.eraseRoot(ctx, forms[0])
		n += c
	}
	b.staleKeys(func(r keyRef) bool { return r.scope == scope && r.purpose == purpose })
	for _, l := range forms {
		b.cache.dropLine(l)
		b.dropBudgets(l)
	}
	if n > 0 {
		b.observe(ctx, Event{Action: EventErase, Purpose: purpose, Scope: scope, Count: n})
	}
	return n, err
}

// eraseWraps deletes the wraps of a line, listing and deleting again until a listing finds none. One listing and its deletes are not
// enough: a wrap written after the listing (a Rewrap pass of another instance whose guarded write landed before this instance's delete
// of its own wrap, or a key made again) is not among the deletes. Once a listing is empty no wrap of the line is left from which a pass
// could write another, because a pass writes only under the guard of its own wrap (wrapMissing). It gives up after eraseAttempts passes
// with errEraseBusy, and returns how many wraps it deleted.
func (b *Block) eraseWraps(ctx context.Context, l line) (int, error) {
	n := 0
	for range eraseAttempts {
		wraps, err := b.listWraps(ctx, l.proven, b.linePrefix(l))
		if err != nil {
			return n, err
		}
		if len(wraps) == 0 {
			return n, nil
		}
		d, err := b.deleteWraps(ctx, wraps)
		n += d
		if err != nil {
			return n, err
		}
	}
	return n, errEraseBusy
}

// rewrap is one rewrap pass: for each data key this instance can open, it writes a wrap for every recipient that lacks one, and it drops
// from the cache every key whose wrap for this instance is gone (an Erase on another instance, or this instance's removal from the
// recipients). It is idempotent: a create that finds the wrap there is fine.
//
// With remove, it then removes the wraps of the recipients that the list does not hold, from each key whose own wrap it saw and whose
// own wraps for the listed recipients are written (removeUnlisted). The cache is dropped before the list is read, so an instance that is
// no longer a recipient forgets its keys even though the pass then refuses it.
//
// Wraps are written in the form of the block's mode (Options.Wraps) only. The drops and the removals are over both forms. A proven wrap
// of this instance that another made is written again as this instance's own, so that no key stays dependent on its maker.
func (b *Block) rewrap(ctx context.Context, remove bool) (written, removed int, err error) {
	if remove && b.opts.Recipients == nil {
		return 0, 0, errNoList
	}
	have := map[keyRef]map[string]wrapItem{}
	for _, proven := range []bool{false, true} {
		all, err := b.listWraps(ctx, proven, b.wrapsPrefix(proven))
		if err != nil {
			return 0, 0, err
		}
		for _, w := range all {
			if have[w.ref] == nil {
				have[w.ref] = map[string]wrapItem{}
			}
			have[w.ref][w.recipient] = w
		}
	}
	changed := b.dropErased(have)
	if err := b.dropMarked(ctx); err != nil {
		return 0, 0, err
	}
	var errs []error
	for _, ref := range changed {
		if !ref.proven {
			continue
		}
		// The wrap of a key this instance held is another one now. It is opened, whoever it names as its maker, so that one that does
		// not open is told (openOwn). Nothing of the dropped key is written, and the key is not kept here.
		key, _, err := b.openOwn(ctx, ref)
		clear(key)
		if err != nil && !errors.Is(err, errUntrusted) && !errors.Is(err, errNoKey) && !errors.Is(err, errNotWrapped) {
			errs = append(errs, err)
		}
	}
	recips, err := b.recipients(ctx)
	if err != nil {
		return 0, 0, err
	}
	failed := map[keyRef]bool{}
	for ref, got := range have {
		own, ok := got[b.recipient]
		if !ok || ref.proven != b.proven() {
			continue // not this instance's to open (another will wrap it for this one), or not of the form this mode writes
		}
		lacks := ref.proven && own.wrap.GetMaker() != b.recipient
		for _, r := range recips {
			if _, ok := got[r.label]; !ok {
				lacks = true
			}
		}
		if !lacks {
			continue
		}
		n, again, err := b.wrapMissing(ctx, ref, recips)
		written += n
		if again != nil {
			// The own wrap is another now: the key held open came from the old one, and the removals are guarded by the new one.
			got[b.recipient] = *again
			b.staleKeys(func(r keyRef) bool { return r == ref })
			b.cache.drop(ref)
		}
		switch {
		case err == nil:
		case errors.Is(err, errUntrusted):
			failed[ref] = true // told as a fact; a pass does not fail over an item that nobody trusted made
		case errors.Is(err, errChanged), errors.Is(err, errNoKey), errors.Is(err, errNotWrapped):
			// The key was erased, or this instance's wrap of it removed or written again, since the listing: nothing was written, and
			// the key that this instance holds open of it is dropped. The next pass looks at the key again.
			failed[ref] = true
			b.staleKeys(func(r keyRef) bool { return r == ref })
			b.cache.drop(ref)
		default:
			failed[ref] = true
			errs = append(errs, err)
		}
	}
	if remove {
		n, err := b.removeUnlisted(ctx, have, recips, failed)
		removed = n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return written, removed, errors.Join(errs...)
}

// wrapMissing writes the wraps of a data key for the recipients of recips that lack one, all in one transaction guarded by this
// instance's own wrap of the key (createGuarded), as the removals of a pass are guarded (deleteForeign). A proven own wrap that another
// instance made is written again in the same transaction, made by this one; it is then returned, as listed.
//
// The guard is taken from a listing of the key's wraps made just before the write, and not from the pass's listing, which may be old by
// the whole pass. That own wrap must be the wrap that the key in hand was opened from (wrapID, kept in the cache entry): a key that was
// erased and made again since it was opened has another own wrap, which the store may give the same version (a version starts at 1 again
// when an item is made again), and the identity tells them apart. So a pass writes no wrap of a key that an Erase removed, whether the
// Erase ran before the pass or between its listing and this listing: errChanged, and nothing is written. Between this listing and the
// write, one store round trip, an Erase alone makes the guard fail (the own wrap is gone); an Erase followed by a remake at the same
// generation passes it, since every wrap is created at version 1 and never updated. That window is the one left open (seal-block.md,
// "Never a wrap of an erased key"). When a condition fails (the guard, or a wrap that another instance wrote first),
// the key's wraps are listed again and the ones still missing are written, at most wrapAttempts times (errWrapBusy after). It returns how
// many wraps it wrote.
func (b *Block) wrapMissing(ctx context.Context, ref keyRef, recips []recipient) (written int, again *wrapItem, err error) {
	err = b.withEntry(ctx, ref, false, func(key []byte, _ bool, from []byte) error {
		for range wrapAttempts {
			now, err := b.listWraps(ctx, ref.proven, b.wrapKey(ref, ""))
			if err != nil {
				return err
			}
			var own wrapItem
			there := map[string]bool{}
			for _, w := range now {
				if w.ref != ref {
					continue
				}
				there[w.recipient] = true
				if w.recipient == b.recipient {
					own = w
				}
			}
			if own.version == 0 || !bytes.Equal(wrapID(own.wrap), from) {
				return errChanged
			}
			var items []wrapItem
			for _, r := range recips {
				if there[r.label] {
					continue
				}
				it, err := b.wrapFor(ctx, ref, r, key)
				if err != nil {
					return err
				}
				items = append(items, it)
			}
			var mine *wrapItem
			if ref.proven && own.wrap.GetMaker() != b.recipient {
				it, err := b.wrapFor(ctx, ref, recipient{label: b.recipient, pub: b.wrapping}, key)
				if err != nil {
					return err
				}
				mine = &it
			}
			if len(items) == 0 && mine == nil {
				return nil // another instance was first for every one
			}
			switch version, err := b.createGuarded(ctx, own, mine, items); {
			case err == nil:
				written = len(items)
				wrote := items
				if mine != nil {
					mine.version = version
					again = mine
					written++
					wrote = append(wrote, *mine)
				}
				for _, it := range wrote {
					b.observe(ctx, Event{Action: EventWrap, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Recipient: it.recipient})
				}
				return nil
			case !errors.Is(err, errTaken):
				return err
			}
			// A condition failed and nothing was written: list the key's wraps again.
		}
		return errWrapBusy
	})
	return written, again, err
}

// removeUnlisted removes, from each data key whose wrap for this instance exists, the wraps of the recipients that are not in recips. It
// leaves alone a key that this instance has no wrap of (it cannot tell that the key keeps a wrap that someone can open), and a key whose
// pass of wrapping failed (the listed recipients may still lack theirs). This instance's own wrap is in recips, because recipients checks
// that, and is never a victim. The delete of each key is guarded by the version of the own wrap (deleteForeign), so a key is not left with
// no wrap even when it is erased at the same moment. Of proven wraps, a key is touched only when its own wrap opens: one that nobody
// trusted made is no key that this instance keeps.
func (b *Block) removeUnlisted(ctx context.Context, have map[keyRef]map[string]wrapItem, recips []recipient, failed map[keyRef]bool) (int, error) {
	listed := make(map[string]bool, len(recips))
	for _, r := range recips {
		listed[r.label] = true
	}
	var groups []foreign
	var errs []error
	for ref, got := range have {
		own, ok := got[b.recipient]
		if !ok || failed[ref] || own.version == 0 {
			continue
		}
		g := foreign{own: own}
		for label, w := range got {
			if !listed[label] && label != b.recipient {
				g.victims = append(g.victims, w)
			}
		}
		if len(g.victims) > 0 && ref.proven {
			err := b.withEntry(ctx, ref, false, func(_ []byte, _ bool, from []byte) error {
				if !bytes.Equal(wrapID(own.wrap), from) {
					return errChanged
				}
				return nil
			})
			switch {
			case err == nil:
			case errors.Is(err, errUntrusted), errors.Is(err, errNoKey), errors.Is(err, errNotWrapped):
				continue
			case errors.Is(err, errChanged):
				b.staleKeys(func(r keyRef) bool { return r == ref })
				b.cache.drop(ref)
				continue
			default:
				errs = append(errs, err)
				continue
			}
		}
		if len(g.victims) > 0 {
			sort.Slice(g.victims, func(i, j int) bool { return g.victims[i].recipient < g.victims[j].recipient })
			groups = append(groups, g)
		}
	}
	sort.Slice(groups, func(i, j int) bool { return b.wrapKey(groups[i].own.ref, "") < b.wrapKey(groups[j].own.ref, "") })
	gone, err := b.deleteForeign(ctx, groups)
	for _, w := range gone {
		b.observe(ctx, Event{Action: EventUnwrap, Purpose: w.ref.purpose, Scope: w.ref.scope, Generation: w.ref.generation, Recipient: w.recipient})
	}
	return len(gone), errors.Join(append(errs, err)...)
}

// dropErased drops from the cache the data keys that have no wrap for this instance any more, and those whose wrap for this instance is
// another wrap than the one the key was opened from (wrapID): the key was erased and made again at the same generation, so the cached key
// is the erased one. The listing of the pass is the proof; a key made after the listing was taken is dropped for nothing and opened again
// from its wrap. The opens and the makes of keys with no wrap for this instance that are under way are marked first, so that one that
// read the wrap before it went does not put its key after the drop. It returns the dropped keys whose wrap for this instance is there and
// is another.
func (b *Block) dropErased(have map[keyRef]map[string]wrapItem) (changed []keyRef) {
	lines := map[line]bool{}
	for ref := range have {
		lines[ref.line()] = true
	}
	b.staleKeys(func(r keyRef) bool {
		_, ok := have[r][b.recipient]
		return !ok
	})
	b.cache.mu.Lock()
	var gone []keyRef
	for ref, e := range b.cache.m {
		if w, ok := have[ref][b.recipient]; !ok || !bytes.Equal(wrapID(w.wrap), e.from) {
			gone = append(gone, ref)
			if ok {
				changed = append(changed, ref)
			} else {
				delete(b.cache.current, ref.line()) // the next call reads the line again, and tells what it finds
			}
		}
	}
	for l := range b.cache.current {
		if !lines[l] {
			delete(b.cache.current, l)
		}
	}
	b.cache.mu.Unlock()
	for _, ref := range gone {
		b.cache.drop(ref)
	}
	return changed
}
