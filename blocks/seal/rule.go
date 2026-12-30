package seal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/wrap"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// Which generation of a data key is the current one (docs/seal-block.md, "Which generation is the current one", record 0100). The block
// takes a generation when it is near enough to the ones below it: from the lowest up, each at most reach above the greater of the base
// and the highest taken so far. The base is the greatest of 1, the least generation that the host's options name for the line, and the
// highest generation that this process has taken and opened or made.

const (
	// reach is the most that a generation may stand above the one below it, or above the base, and be taken.
	reach = 1024
	// maxAside is the most generations that do not open that one rotation puts aside.
	maxAside = 16
	// maxAsks is the most that one call of Seal or Mac asks the key port about items that do not open: 2 asks for a proven wrap, 1 for a
	// wrap of the first form and for a data key under the root (asksFor).
	maxAsks = 32
	// forever is how long the block remembers that an item did not open: for the process, until Forget.
	forever = 100 * 365 * 24 * time.Hour
	// maxMissingTold bounds what the block remembers of the missing generations that it has told. A full memory is emptied.
	maxMissingTold = 1 << 16
)

// MaxMinGeneration is the highest least generation that the options may name (Purpose.MinGeneration, Purpose.ScopeMinGeneration): the
// highest number less 65,536, so that there are always numbers left for rotations.
const MaxMinGeneration uint32 = math.MaxUint32 - 1<<16

var (
	// errRotate says that the newest generation of a line is below its base: a rotation ends it.
	errRotate = errors.New("seal: the line needs a rotation")
	// errWaits says that the generation to use is one that this instance cannot open.
	errWaits = errors.New("seal: the newest generation does not open for this instance")
	// errHeld says that the newest generation here is above the one that a rotation asked for.
	errHeld = errors.New("seal: the line is above the generation asked for")
	// errNotNext says that a rotation would make another number than the one asked for.
	errNotNext = errors.New("seal: the generation asked for is not the next one")
	// errNothing says that a line has no generation to rotate.
	errNothing = errors.New("seal: there is nothing to rotate")
	// errFull says that every number a rotation may make has an item.
	errFull = errors.New("seal: no number is free within reach")
	// errUnopened says that a wrap of the first form does not open.
	errUnopened = errors.New("seal: the wrap does not open")
)

// asks is what one call of Seal or Mac may still ask the key port about items that do not open. The call's own goroutine alone uses it.
type asks struct{ left int }

type asksKey struct{}

// withAsks gives a call its budget of asks.
func withAsks(ctx context.Context) context.Context {
	return context.WithValue(ctx, asksKey{}, &asks{left: maxAsks})
}

// asksOf is the budget of the call, or nil for a call that has none.
func asksOf(ctx context.Context) *asks {
	a, _ := ctx.Value(asksKey{}).(*asks)
	return a
}

// spend takes n asks from the budget and says whether it had them. A nil budget has no limit.
func (a *asks) spend(n int) bool {
	if a == nil {
		return true
	}
	a.left -= n
	return a.left >= 0
}

// asksFor is what one item of a line that does not open asks of the key port.
func (b *Block) asksFor(l line) int {
	if l.proven && !b.underRoot() {
		return 2
	}
	return 1
}

// memory is what the block remembers of its lines for as long as the process runs. Forget does not clear it.
type memory struct {
	mu sync.Mutex
	// taken is, for each line, the highest generation that this process has taken and opened or made. It has no limit: an entry that was
	// dropped would make the process one that had never seen the line.
	taken map[line]uint32
	// erased holds the lines that this instance erased and has not taken a generation of since: a lower one is nothing to tell there.
	erased map[line]bool
	// lower is the lower generation that was last told of a line.
	lower map[line]uint32
	// missing and over are what has been told once: a missing generation, and one that was passed over.
	missing map[keyRef]bool
	over    map[keyRef]bool
}

func newMemory() *memory {
	return &memory{taken: map[line]uint32{}, erased: map[line]bool{}, lower: map[line]uint32{}, missing: map[keyRef]bool{}, over: map[keyRef]bool{}}
}

func (m *memory) takenOf(l line) (uint32, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.taken[l]
	return g, ok
}

func (m *memory) take(l line, g uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taken[l] = max(m.taken[l], g)
	delete(m.erased, l)
}

func (m *memory) erase(l line) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.taken[l]; ok {
		m.erased[l] = true
	}
}

// fell says whether newest, lower than taken, has not been told yet.
func (m *memory) fell(l line, taken, newest uint32) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if newest >= taken {
		delete(m.lower, l)
		return false
	}
	if told, ok := m.lower[l]; (ok && told == newest) || m.erased[l] {
		return false
	}
	m.lower[l] = newest
	return true
}

// once says whether ref is new in told, and adds it. A map that holds limit entries is emptied first.
func (m *memory) once(told map[keyRef]bool, ref keyRef, limit int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if told[ref] {
		return false
	}
	if len(told) >= limit {
		clear(told)
	}
	told[ref] = true
	return true
}

// least is the least generation that the options name for a line, or 0.
func (b *Block) least(l line) uint32 {
	p := b.purposes[l.purpose]
	return max(p.MinGeneration, p.ScopeMinGeneration[l.scope])
}

// generation is one number of a line as the store holds it: it has an item, whoever wrote it.
type generation struct {
	n uint32
	// own says that the item is for this instance too: its own wrap, or under the root the data key.
	own bool
	// can says that this instance can open it, as far as it knows without trying.
	can bool
	// bad says that the item for this instance is not one that opens: the host is told of it.
	bad bool
	// failed says that it did not open in this process, or under the root that it is of no form that opens.
	failed bool
	// from is the identity of the item that a key opened from it keeps (entry.from).
	from []byte
}

// listItems returns the generations of a line that have an item, from the lowest.
func (b *Block) listItems(ctx context.Context, l line) ([]generation, error) {
	prefix := b.linePrefix(l)
	if b.underRoot() {
		prefix = b.rootPrefix(l)
	}
	items, err := b.queryAll(ctx, prefix)
	if err != nil {
		return nil, err
	}
	found := map[uint32]*generation{}
	at := func(n uint32) *generation {
		g := found[n]
		if g == nil {
			g = &generation{n: n}
			found[n] = g
		}
		return g
	}
	var believed map[string]bool // the makers that the block believes, asked for once, when a wrap needs it
	for _, it := range items {
		if b.underRoot() {
			ref, ok := b.rootRef(l, prefix, string(it.GetKey()))
			if !ok {
				continue
			}
			b.judgeRoot(at(ref.generation), ref, it.GetValue())
			continue
		}
		ref, who, ok := b.parseWrapKey(string(it.GetKey()), l.proven)
		if !ok || ref.line() != l {
			continue
		}
		g := at(ref.generation)
		if who != b.recipient {
			continue
		}
		if err := b.judgeWrap(ctx, g, ref, it.GetValue(), &believed); err != nil {
			return nil, err
		}
	}
	out := make([]generation, 0, len(found))
	for _, g := range found {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(x, y generation) int { return int(int64(x.n) - int64(y.n)) })
	return out, nil
}

// judgeRoot says of a stored data key under the root whether this instance can open it.
func (b *Block) judgeRoot(g *generation, ref keyRef, value []byte) {
	digest := sha256.Sum256(value)
	g.own, g.from = true, digest[:]
	item := &sealv1alpha1.RootDataKey{}
	g.can = proto.Unmarshal(value, item) == nil && item.GetForm() == rootForm && len(item.GetBlob()) > 0 && len(item.GetBlob()) <= MaxWrappedBlob &&
		!b.didNotOpen(found{ref: ref, digest: digest})
	g.bad, g.failed = !g.can, !g.can
}

// judgeWrap says of this instance's wrap whether it can open it: it is a wrap of this key, its maker is one that the block believes (a
// proven wrap; believed holds them for one read), and it did not fail to open in this process. A wrap that cannot be decoded or is
// malformed has failed. One whose maker is only unknown has not: it may open once the maker is listed.
func (b *Block) judgeWrap(ctx context.Context, g *generation, ref keyRef, value []byte, believed *map[string]bool) error {
	g.own = true
	w := &sealv1alpha1.DataKeyWrap{}
	if proto.Unmarshal(value, w) != nil {
		g.bad, g.failed = true, true
		return nil
	}
	g.from = wrapID(w)
	ok := w.GetPurpose() == ref.purpose && w.GetGeneration() == ref.generation && w.GetRecipient() == b.recipient && (!ref.proven || w.GetMaker() != "")
	if _, err := wrap.ParsePublic(w.GetEphemeralPublic()); err != nil {
		ok = false
	}
	if !ok {
		g.bad, g.failed = true, true
		return nil
	}
	if ref.proven && w.GetMaker() != b.recipient {
		if *believed == nil {
			labels, err := b.makerLabels(ctx)
			if err != nil {
				return err
			}
			*believed = labels
		}
		ok = (*believed)[w.GetMaker()]
	}
	g.failed = b.didNotOpen(found{ref: ref, digest: sha256.Sum256(value)})
	g.can = ok && !g.failed
	g.bad = !g.can
	return nil
}

// take is how far the rule goes through a sorted set of generations from base: the highest one taken, or 0.
func take(set []uint32, base uint32) (got uint32) {
	top := base
	for _, g := range set {
		if uint64(g) > uint64(top)+reach {
			break
		}
		got, top = g, max(top, g)
	}
	return got
}

// pick is the rule over one read of a line: base is the greatest of 1, the least generation and what the process has taken; planned says
// that one of the last two names it; all are the generations with an item and open those that this instance can open, both sorted. newest
// is the generation to use, 0 for none; waits says that this instance cannot open it; start is the generation that the rule started from
// because nothing was near enough, or 0.
func pick(base uint32, planned bool, all, open []uint32) (newest uint32, waits bool, start uint32) {
	if g := take(open, base); g != 0 {
		return g, false, 0
	}
	if g := take(all, base); g != 0 {
		return g, true, 0
	}
	switch {
	case planned || len(all) == 0:
		return 0, false, 0
	case len(open) > 0:
		return take(open, open[0]), false, open[0]
	}
	return take(all, all[0]), true, all[0]
}

// view is a line as one read of the store shows it under the rule.
type view struct {
	base, newest uint32
	planned      bool     // the base is named by the options or by what this process has taken
	items        []uint32 // the generations with an item, from the lowest
	waits        bool     // the rule's generation is one that this instance cannot open
	over         bool     // as many generations as one rotation puts aside did not open
	aside        bool     // a generation was put aside as one that does not open, now or earlier in this process
}

// verdict is why a seal under the line is refused, or nil. An empty line has none: its first generation is made (firstKey).
func (v view) verdict() error {
	switch {
	case len(v.items) == 0:
		return nil
	case v.waits || v.over:
		return errWaits
	case v.newest < v.base && v.planned:
		return errRotate
	case v.newest == 0:
		return errWaits
	}
	return nil
}

// look reads a line from the store and applies the rule to it. It opens the generation that the rule names, to know that it opens; one that
// does not is put aside and the rule applied to the others, at most limit times (0: no limit of its own), and never beyond the call's
// budget of asks (a look with neither has a budget of its own).
func (b *Block) look(ctx context.Context, l line, limit int) (view, error) {
	budget, cost := asksOf(ctx), b.asksFor(l)
	if budget == nil && limit == 0 {
		budget = &asks{left: maxAsks}
	}
walk:
	for range 3 {
		// Read before the store is listed: what another call takes meanwhile is not a generation that this listing lacks.
		taken, had := b.memory.takenOf(l)
		least := b.least(l)
		items, err := b.listItems(ctx, l)
		if err != nil {
			return view{}, err
		}
		v := view{base: max(1, least, taken), planned: had || least > 0}
		all := make([]uint32, 0, len(items))
		for _, it := range items {
			all = append(all, it.n)
			v.aside = v.aside || it.failed
			if it.own {
				b.dropChanged(l.at(it.n), it.from)
			}
		}
		v.items = all
		failed := map[uint32]bool{}
		var open []uint32
		for _, it := range items {
			if it.can {
				open = append(open, it.n)
			}
		}
		var start uint32
		for {
			var n uint32
			n, v.waits, start = pick(v.base, v.planned, all, open)
			v.newest = n
			if n == 0 || v.waits {
				break
			}
			if budget != nil && budget.left < cost && b.cache.get(l.at(n)) == nil {
				v.over, v.newest = true, 0 // the next call goes on: what did not open is remembered
				break
			}
			// Whether a generation stands above this one that was not used: the block then falls back to a key it may have held.
			fallback := slices.ContainsFunc(items, func(it generation) bool { return it.n > n && (it.bad || failed[it.n]) })
			err := b.openCurrent(ctx, l.at(n), fallback)
			if errors.Is(err, errUntrusted) || errors.Is(err, errRootBlob) || errors.Is(err, errUnopened) {
				failed[n], v.aside = true, true
				budget.spend(cost)
				open = slices.DeleteFunc(open, func(g uint32) bool { return g == n })
				if limit > 0 && len(failed) >= limit {
					v.over, v.newest = true, 0
					break
				}
				continue // the rule over the others
			}
			switch {
			case err == nil:
				b.memory.take(l, n)
			case errors.Is(err, errNoKey), errors.Is(err, errNotWrapped):
				// The item went between the listing and the open: the use of the key says what is there.
			case errors.Is(err, errKeyStale):
				continue walk
			default:
				return view{}, err
			}
			break
		}
		b.tellLine(ctx, l, v, items, open, start, taken, had)
		return v, nil
	}
	return view{}, errKeyStale
}

// tellLine tells the host what is unusual in a line as just read. It refuses nothing.
func (b *Block) tellLine(ctx context.Context, l line, v view, items []generation, open []uint32, start, taken uint32, had bool) {
	warn := func(g uint32, reason string) {
		b.observe(ctx, Event{Action: EventWarning, Purpose: l.purpose, Scope: l.scope, Generation: g, Reason: reason})
	}
	usable := v.newest
	if v.waits {
		usable = 0
	}
	if had && !v.over && b.memory.fell(l, taken, v.newest) {
		warn(v.newest, WarningLower)
	}
	for _, it := range items {
		if it.n > usable && it.own && it.bad {
			b.tellUntrusted(ctx, l.at(it.n))
		}
	}
	// A generation near the current one, or the one the instance waits for, that has wraps and none for it: the highest such.
	for _, it := range slices.Backward(items) {
		if !it.own && (it.n > usable || (v.waits && it.n == v.newest)) && uint64(it.n) <= uint64(max(v.base, v.newest))+reach {
			b.warnLine(ctx, l, it.n, WarningNotWrapped)
			break
		}
	}
	over := func(g uint32) {
		if b.memory.once(b.memory.over, l.at(g), maxRemembered) {
			warn(g, WarningPassedOver)
		}
	}
	if start != 0 {
		over(start)
	}
	// The first that the rule did not take: that one and all above it are passed over.
	if i := slices.IndexFunc(open, func(g uint32) bool { return g > v.newest }); i >= 0 && !v.over {
		over(open[i])
	}
}

// dropChanged drops a cached key whose item, as listed, is not the one it was opened from. It does not wait for the calls that are using
// the key.
func (b *Block) dropChanged(ref keyRef, from []byte) {
	if e := b.cache.get(ref); e != nil && !bytes.Equal(e.from, from) {
		b.staleKeys(func(r keyRef) bool { return r == ref })
		b.cache.discard(ref)
	}
}

// openCurrent makes sure that the generation to use opens: a key that is cached still was opened from the item as listed (dropChanged).
// With fallback the mark of a cached key is read again, as it may have been written since.
func (b *Block) openCurrent(ctx context.Context, ref keyRef, fallback bool) error {
	if e := b.cache.get(ref); e != nil {
		if fallback && !e.compromised {
			return b.readMarkAgain(ctx, ref)
		}
		return nil
	}
	_, err := b.openShared(ctx, ref)
	return err
}

// readMarkAgain reads the mark of a key that the cache holds without one, and drops the key when it is marked now, so that the next use
// opens it with its mark. It does not wait for the calls that are using the key.
func (b *Block) readMarkAgain(ctx context.Context, ref keyRef) error {
	marked, err := b.readMarkBounded(ctx, ref)
	if err != nil || !marked {
		return err
	}
	b.staleKeys(func(r keyRef) bool { return r == ref })
	b.cache.discard(ref)
	return nil
}

// refuseLine tells, once for each line and number in a process, of a generation that is missing: the refusal that the line needs a rotation.
func (b *Block) refuseLine(ctx context.Context, l line, missing uint32) error {
	if b.memory.once(b.memory.missing, l.at(missing), maxMissingTold) {
		b.observe(ctx, Event{Action: EventWarning, Purpose: l.purpose, Scope: l.scope, Generation: missing, Reason: WarningRotate})
	}
	return errRotate
}

// current returns the current generation of a line, or 0 when the line has none yet. It is cached for the time to live.
func (b *Block) current(ctx context.Context, l line) (uint32, error) {
	if g, ok := b.cache.generation(l); ok {
		return g, nil
	}
	v, err := b.look(ctx, l, 0)
	if err != nil {
		return 0, err
	}
	switch err := v.verdict(); {
	case errors.Is(err, errRotate):
		return 0, b.refuseLine(ctx, l, v.base)
	case err != nil:
		return 0, err
	case len(v.items) == 0:
		return 0, nil
	}
	b.cache.setGeneration(l, v.newest)
	return v.newest, nil
}

// listed reads the line from the store, not from the cache.
func (b *Block) listed(ctx context.Context, l line) (uint32, error) {
	b.cache.forgetGeneration(l)
	return b.current(ctx, l)
}

// firstKey makes the first generation of a line that has none: 1, or the number above what this process has taken. A least generation
// above that number is reached by a rotation, not here. Without mayCreate (Decision.MayCreate) no key is made: errNoKey.
func (b *Block) firstKey(ctx context.Context, l line, mayCreate bool) (uint32, error) {
	taken, _ := b.memory.takenOf(l)
	v, err := b.look(ctx, l, 0)
	if err != nil {
		return 0, err
	}
	if len(v.items) > 0 {
		return b.listed(ctx, l) // another call made it
	}
	if !mayCreate {
		return 0, errNoKey
	}
	if taken == math.MaxUint32 {
		return 0, errExhausted
	}
	if least := b.least(l); least > taken+1 {
		return 0, b.refuseLine(ctx, l, least)
	}
	return b.makeNext(ctx, l, v.items, taken, 0)
}

// marks returns the numbers of a line that have a mark.
func (b *Block) marks(ctx context.Context, l line) ([]uint32, error) {
	kind := "mark"
	if b.underRoot() {
		kind = "rootmark"
	}
	prefix := b.opts.KeyPrefix + formed(kind, l.proven) + "/" + scopePart(l.scope) + "/" + l.purpose + "/"
	keys, err := b.listKeys(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, k := range keys {
		if ref, ok := b.rootRef(l, prefix, k); ok {
			out = append(out, ref.generation)
		}
	}
	return out, nil
}

// makeNext makes the lowest number above top, at most reach above it, that has no item and no mark, and returns it: items are the numbers
// that had an item when the line was read. A target that is not 0 is the only number it may make. The line's lock is held for the make and
// not for the choice, so two calls that choose together make one generation.
func (b *Block) makeNext(ctx context.Context, l line, items []uint32, top, target uint32) (uint32, error) {
	marked, err := b.marks(ctx, l)
	if err != nil {
		return 0, err
	}
	used := map[uint32]bool{}
	for _, g := range slices.Concat(items, marked) {
		used[g] = true
	}
	unlock, err := b.makeLocks.lock(ctx, l)
	if err != nil {
		return 0, err
	}
	defer unlock()
	lost := 0
	for n := top; ; {
		if n, err = free(n, top, used); err != nil {
			return 0, err
		}
		if target != 0 && n != target {
			return 0, errNotNext
		}
		_, err := b.makeLocked(ctx, l.at(n))
		switch {
		case err == nil, errors.Is(err, errNotKept):
			b.memory.take(l, n)
			b.cache.forgetGeneration(l)
			b.cache.setGeneration(l, n)
			return n, nil
		case errors.Is(err, errNotWrapped), errors.Is(err, errRootBlob), errors.Is(err, errUntrusted), errors.Is(err, errUnopened),
			errors.Is(err, errCompromised):
			// Another instance took the number with an item that does not open here, or a mark was written meanwhile.
			// An item that does not open was asked of the key port: it counts in the budget of a Seal or a Mac too.
			unopened := errors.Is(err, errRootBlob) || errors.Is(err, errUntrusted) || errors.Is(err, errUnopened)
			budget := asksOf(ctx)
			if unopened {
				budget.spend(b.asksFor(l))
			}
			if lost++; lost > maxAside || (unopened && budget != nil && budget.left < b.asksFor(l)) {
				return 0, err
			}
		default:
			return 0, err
		}
	}
}

// free returns the lowest number above after, and at most reach above top, that is not used.
func free(after, top uint32, used map[uint32]bool) (uint32, error) {
	for n := uint64(after) + 1; n <= uint64(top)+reach; n++ {
		switch {
		case n > math.MaxUint32:
			return 0, errExhausted
		case !used[uint32(n)]:
			return uint32(n), nil
		}
	}
	return 0, errFull
}

// rotation is what a rotation did: the generation that is current after it, and what stands above that number in the store.
type rotation struct {
	generation uint32
	above      uint32 // the highest number with an item or a mark within reach above the generation, or 0: the rotation is not finished
	far        uint32 // the lowest number with one further above, or 0
	unread     bool   // the store did not answer after the make: what stands above is not known
	marked     bool   // the generation has a mark: seals under it are refused until a rotation
}

func (r rotation) finished() bool { return r.above == 0 && !r.unread && !r.marked }

// standing reads what stands above a generation.
func (b *Block) standing(ctx context.Context, l line, g uint32) (rotation, error) {
	r := rotation{generation: g}
	marked, err := b.marks(ctx, l)
	if err != nil {
		return r, err
	}
	r.marked = slices.Contains(marked, g)
	items, err := b.listItems(ctx, l)
	if err != nil {
		return r, err
	}
	for _, it := range items {
		marked = append(marked, it.n)
	}
	for _, n := range marked {
		switch {
		case n <= g:
		case uint64(n) <= uint64(g)+reach:
			r.above = max(r.above, n)
		case r.far == 0 || n < r.far:
			r.far = n
		}
	}
	return r, nil
}

// rotate makes the generation after the current one of a line, or finds that another instance made it. A target that is not 0 is the
// generation that the caller asks for: nothing is made when it is the current one already.
func (b *Block) rotate(ctx context.Context, l line, target uint32) (rotation, error) {
	v, err := b.look(ctx, l, maxAside)
	if err != nil {
		return rotation{}, err
	}
	switch {
	case len(v.items) == 0 && !v.planned:
		return rotation{}, errNothing
	case (v.waits || v.over) && (!v.planned || !v.aside):
		// Nothing is made beside keys that this instance cannot open, unless it knows the line and saw them fail.
		return rotation{}, errWaits
	}
	top := v.base
	if usable := v.verdict() == nil && len(v.items) > 0; usable {
		top = max(top, v.newest)
		if target != 0 && v.newest == target {
			b.cache.forgetGeneration(l)
			b.cache.setGeneration(l, target)
			return b.standing(ctx, l, target)
		}
	}
	// Also when the item of the generation taken is gone: the process took it.
	if target != 0 && target < top {
		return rotation{}, errHeld
	}
	g, err := b.makeNext(ctx, l, v.items, top, target)
	// While the reading is not at its end, the number asked for may be the current generation: repeating the call goes on.
	// The same when every number within reach is taken: the numbers further on in the reading may move the current generation.
	if (errors.Is(err, errNotNext) || errors.Is(err, errFull) && target != 0) && v.over {
		return rotation{}, errWaits
	}
	if err != nil {
		return rotation{}, err
	}
	return b.rotated(ctx, l, g, "")
}

// rotateFrom moves a line past generation g: to the newest generation when another instance has already made one, or to the next number,
// which it makes. The seal limit and a compromised mark use it, so that two instances that meet the same limit make one generation, not
// two. A line that needs a rotation for a generation that is missing is left to the host: the block does not rotate for that by itself.
func (b *Block) rotateFrom(ctx context.Context, l line, g uint32, reason string) (rotation, error) {
	v, err := b.look(ctx, l, maxAside)
	if err != nil {
		return rotation{}, err
	}
	switch err := v.verdict(); {
	case errors.Is(err, errRotate):
		return rotation{}, b.refuseLine(ctx, l, v.base)
	case err != nil:
		return rotation{}, err
	case v.newest > g:
		b.cache.forgetGeneration(l)
		b.cache.setGeneration(l, v.newest)
		return b.standing(ctx, l, v.newest)
	}
	n, err := b.makeNext(ctx, l, v.items, max(g, v.base), 0)
	if err != nil {
		return rotation{}, err
	}
	return b.rotated(ctx, l, n, reason)
}

// rotated tells of a rotation that was made, and of one that is not finished.
func (b *Block) rotated(ctx context.Context, l line, g uint32, reason string) (rotation, error) {
	b.observe(ctx, Event{Action: EventRotate, Purpose: l.purpose, Scope: l.scope, Generation: g, Reason: reason})
	r, err := b.standing(ctx, l, g)
	if err != nil {
		// The generation is made: the call succeeds, and says nothing of what stands above it.
		return rotation{generation: g, unread: true}, nil //nolint:nilerr // see above
	}
	if !r.finished() {
		b.observe(ctx, Event{Action: EventWarning, Purpose: l.purpose, Scope: l.scope, Generation: r.above, Reason: WarningUnfinished})
	}
	return r, nil
}

// queryAll returns every item under a prefix.
func (b *Block) queryAll(ctx context.Context, prefix string) ([]*storev1alpha1.DriverItem, error) {
	var out []*storev1alpha1.DriverItem
	var token []byte
	for range 100_000 {
		res, err := b.opts.Items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{Prefix: []byte(prefix), PageSize: 500, PageToken: token, Linearizable: true}))
		if err != nil {
			return nil, errStore
		}
		out = append(out, res.Msg.GetItems()...)
		if token = res.Msg.GetNextPageToken(); len(token) == 0 {
			return out, nil
		}
	}
	return nil, errStore
}
