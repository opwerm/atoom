package seal

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// The seal limit and the compromised marks (docs/seal-block.md, "The seal limit", "Compromised generations"). Two more kinds of item,
// beside the wraps:
//
//	<prefix>count/<scope>/<purpose>/<generation>  ->  SealCounter     the seals reserved from the generation
//	<prefix>mark/<scope>/<purpose>/<generation>   ->  GenerationMark  the generation is compromised
//
// The generations of proven wraps have them under count2/ and mark2/, those of data keys under the root under rootcount/ and rootmark/.

// errLimit says the generation has no seal left: the block rotates.
var errLimit = errors.New("seal: the generation has made its seals")

// errCompromised says the generation is marked compromised: it seals no more.
var errCompromised = errors.New("seal: the generation is compromised")

// reserveAttempts bounds the conditional updates of a counter that other instances keep changing under one reservation.
const reserveAttempts = 16

// budget is what an instance has reserved of a generation and not used yet.
type budget struct {
	// held has room for one: who has put into it may read and write left. It is a channel, so that a wait for it ends with the
	// waiter's context.
	held chan struct{}
	left uint64
}

func (b *Block) stateKey(kind string, ref keyRef) string {
	if b.underRoot() {
		kind = "root" + kind // the generations of data keys under the root are numbered apart from the wrapped ones
	}
	return b.opts.KeyPrefix + formed(kind, ref.proven) + "/" + scopePart(ref.scope) + "/" + ref.purpose + "/" + strconv.FormatUint(uint64(ref.generation), 10)
}

func (b *Block) budgetOf(ref keyRef) *budget {
	b.budgetMu.Lock()
	defer b.budgetMu.Unlock()
	bu := b.budgets[ref]
	if bu == nil {
		bu = &budget{held: make(chan struct{}, 1)}
		b.budgets[ref] = bu
	}
	return bu
}

// dropBudgets forgets what this instance reserved of a line's generations (the line was erased, with its counters).
func (b *Block) dropBudgets(l line) {
	b.budgetMu.Lock()
	defer b.budgetMu.Unlock()
	for ref := range b.budgets {
		if ref.line() == l {
			delete(b.budgets, ref)
		}
	}
}

// dropAllBudgets forgets everything this instance reserved. A call that holds one of the budgets goes on with it, and no other finds it.
func (b *Block) dropAllBudgets() {
	b.budgetMu.Lock()
	defer b.budgetMu.Unlock()
	clear(b.budgets)
}

// take takes one seal from this instance's budget of ref, reserving N more in the durable counter when the budget is empty. errLimit
// when the generation has made SealsPerGeneration seals, counted over every instance: what an instance reserved is counted whether it
// was used or not, so the counter is an upper bound of the seals, and a generation never makes more than the limit.
//
// The wait for the budget and the reservation are one span under the block's time limit, so a store that does not answer holds no call
// longer, however many wait. A reservation that the limit ends adds nothing to the budget, also when its write reaches the store later:
// those seals are counted and not made.
func (b *Block) take(ctx context.Context, ref keyRef) error {
	bu := b.budgetOf(ref)
	bounded, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	select {
	case bu.held <- struct{}{}:
	case <-bounded.Done():
		if err := ctx.Err(); err != nil {
			return err
		}
		return errStore
	}
	defer func() { <-bu.held }()
	if bu.left == 0 {
		n, err := b.reserve(bounded, ref)
		if err != nil {
			if own := ownEnd(ctx); own != nil {
				return own // the caller's context ended first: that is its answer, not the store's silence
			}
			return err
		}
		bu.left = n
	}
	bu.left--
	return nil
}

// ownEnd is how ctx ended, or nil while it has not. A store may answer the end of a deadline before this side's timer has fired: it is
// told the time left in whole milliseconds, so it may be done up to one of them early.
func ownEnd(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && time.Until(d) <= time.Millisecond {
		return context.DeadlineExceeded
	}
	return nil
}

// reserve adds up to N seals to the durable counter of ref by a conditional update, and returns how many it added.
func (b *Block) reserve(ctx context.Context, ref keyRef) (uint64, error) {
	key := []byte(b.stateKey("count", ref))
	for range reserveAttempts {
		var reserved, version uint64
		res, err := b.opts.Items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: key, Linearizable: true}))
		switch {
		case err == nil:
			c := &sealv1alpha1.SealCounter{}
			if proto.Unmarshal(res.Msg.GetItem().GetValue(), c) != nil {
				return 0, errors.New("seal: a counter does not decode")
			}
			reserved, version = c.GetReserved(), res.Msg.GetItem().GetVersion()
		case connect.CodeOf(err) == connect.CodeNotFound:
		default:
			return 0, errStore
		}
		limit := b.opts.SealsPerGeneration
		if reserved >= limit {
			return 0, errLimit
		}
		n := min(uint64(b.opts.SealReservation), limit-reserved)
		v, err := proto.Marshal(&sealv1alpha1.SealCounter{Reserved: reserved + n})
		if err != nil {
			return 0, err
		}
		cond := &storev1alpha1.Condition{Key: key, Expect: &storev1alpha1.Condition_Absent{Absent: true}}
		if version != 0 {
			cond.Expect = &storev1alpha1.Condition_Version{Version: version}
		}
		_, err = b.create(ctx, &storev1alpha1.TransactRequest{
			Conditions: []*storev1alpha1.Condition{cond},
			Puts:       []*storev1alpha1.Put{{Key: key, Value: v}},
		})
		switch {
		case err == nil:
			return n, nil
		case errors.Is(err, errImporting):
			return 0, err
		case !aborted(err):
			return 0, errStore
		}
		// Another instance reserved in between: read the counter again.
	}
	return 0, errStore
}

// readMark reads whether a generation is marked compromised. An item there that does not decode counts as a mark.
func (b *Block) readMark(ctx context.Context, ref keyRef) (bool, error) {
	res, err := b.opts.Items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte(b.stateKey("mark", ref)), Linearizable: true}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return false, nil
		}
		return false, errStore
	}
	m := &sealv1alpha1.GenerationMark{}
	if proto.Unmarshal(res.Msg.GetItem().GetValue(), m) != nil {
		return true, nil
	}
	return m.GetCompromised(), nil
}

// readMarkBounded is readMark under the block's own time limit, for a read that nothing else bounds: a lost read must not hold a line's
// lock, or a caller that has no end of its own.
func (b *Block) readMarkBounded(ctx context.Context, ref keyRef) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	return b.readMark(ctx, ref)
}

// writeMark marks a generation compromised. A mark is never taken back: it is written over whatever is there.
func (b *Block) writeMark(ctx context.Context, ref keyRef) error {
	v, err := proto.Marshal(&sealv1alpha1.GenerationMark{Compromised: true})
	if err != nil {
		return err
	}
	_, err = b.create(ctx, &storev1alpha1.TransactRequest{
		Puts: []*storev1alpha1.Put{{Key: []byte(b.stateKey("mark", ref)), Value: v}},
	})
	if err != nil {
		if errors.Is(err, errImporting) {
			return err
		}
		return errStore
	}
	return nil
}

// listKeys lists the keys of the items under a prefix.
func (b *Block) listKeys(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	var token []byte
	for range 100_000 {
		res, err := b.opts.Items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{Prefix: []byte(prefix), PageSize: 500, PageToken: token, Linearizable: true}))
		if err != nil {
			return nil, errStore
		}
		for _, it := range res.Msg.GetItems() {
			out = append(out, string(it.GetKey()))
		}
		if token = res.Msg.GetNextPageToken(); len(token) == 0 {
			return out, nil
		}
	}
	return nil, errStore
}

// deleteLineState deletes the items of the kinds given, counters and marks, of every generation of a line.
func (b *Block) deleteLineState(ctx context.Context, l line, kinds ...string) error {
	for _, kind := range kinds {
		keys, err := b.listKeys(ctx, b.opts.KeyPrefix+formed(kind, l.proven)+"/"+scopePart(l.scope)+"/"+l.purpose+"/")
		if err != nil {
			return err
		}
		if err := b.deleteKeys(ctx, keys); err != nil {
			return err
		}
	}
	return nil
}

// deleteKeys deletes items by their keys, in batches the strictest driver takes.
func (b *Block) deleteKeys(ctx context.Context, keys []string) error {
	for start := 0; start < len(keys); start += maxDeletes {
		req := &storev1alpha1.TransactRequest{}
		for _, k := range keys[start:min(start+maxDeletes, len(keys))] {
			req.Deletes = append(req.Deletes, &storev1alpha1.Delete{Key: []byte(k)})
		}
		if _, err := b.transact(ctx, req); err != nil {
			if errors.Is(err, errImporting) {
				return err
			}
			return errStore
		}
	}
	return nil
}

// dropMarked drops from the cache every key whose generation is marked and whose entry does not know it yet, and forgets the current
// generation of its line: a Rewrap pass is how a mark reaches an instance before its cache entry ends.
func (b *Block) dropMarked(ctx context.Context) error {
	marked := map[keyRef]bool{}
	for _, proven := range []bool{false, true} {
		prefix := b.opts.KeyPrefix + formed("mark", proven) + "/"
		keys, err := b.listKeys(ctx, prefix)
		if err != nil {
			return err
		}
		for _, k := range keys {
			parts := strings.Split(strings.TrimPrefix(k, prefix), "/")
			if len(parts) != 3 {
				continue
			}
			if ref, ok := parseRef(parts, proven); ok {
				marked[ref] = true
			}
		}
	}
	if len(marked) > 0 {
		// Before the drops, as MarkCompromised does: an open of a marked generation that is under way may have read the mark before it
		// was written, and must not put its key unmarked after the drop.
		b.staleKeys(func(r keyRef) bool { return marked[r] })
	}
	b.cache.mu.Lock()
	var stale []keyRef
	for ref, e := range b.cache.m {
		if marked[ref] && !e.compromised {
			stale = append(stale, ref)
		}
	}
	b.cache.mu.Unlock()
	for _, ref := range stale {
		b.cache.drop(ref)
		b.cache.forgetGeneration(ref.line())
	}
	return nil
}
