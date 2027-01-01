package seal

// The block beside an import of a file of wraps (package wrapsfile, record 0103; docs/seal-block.md, "While a store is imported").
//
// The import keeps one item, the marker, under the prefix from before it looks at the store until the store holds what the file gives.
// A call that opens, makes, rotates, rewraps, marks or erases a key first passes the gate, which refuses it while the marker is there.
// The block is settled, and passes the gate with no store call, once it has found an item under the prefix, read the marker as absent,
// found the item still there and read no marker again, or has written an item: an import starts on an empty store alone, so none starts
// on this one unless the store is emptied. While it is not settled, each look drops what its cache holds. On an empty store it remembers
// nothing, and the call reads the store as holding no key; a first make of wraps looks at its number once more before it writes (createWraps). The import's own items,
// the marker and what lies under it, are not items of the store for this.
//
// Writes are of two kinds. One that deletes, writes over or adds to a data key, a counter or a mark that is there (transact) always holds
// the condition that the marker is absent: an imported wrap starts at version 1, as the guard of a late write may, so nothing else would
// stop that write from removing or replacing it. A first make, a reservation of seals and a mark (create) hold the condition while the
// block is not settled; a settled block reads the marker just before and writes without it, because a condition names the one item in
// every transaction, and a store may cancel transactions that name the same item.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal/internal/marker"
	"atoom.id/common/refusal"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// errImporting says that an import of a file of wraps into the store is not finished.
var errImporting = errors.New("seal: an import of a file of wraps into the store is not finished")

// errBatch says that the store takes no transaction as large as a write of wraps needs.
var errBatch = errors.New("seal: the store takes no transaction of so many wraps")

// The gate reads at most gatePages pages of gatePage items to find one, and looks gateLooks times at a store whose items go as it reads.
const (
	gatePage  = 10
	gatePages = 100
	gateLooks = 3
)

func (b *Block) isSettled() bool { return b.settled.Load()&1 != 0 }

// settle makes the block settled, unless it was taken back since before was read: what a call saw or wrote before that says nothing of
// the store as it is after.
func (b *Block) settle(before uint64) { b.settled.CompareAndSwap(before, before|1) }

// emptyKey is the key of the context value of a call that found the store empty. The value is the block's flag of that call, which is
// taken back when a write of the call meets an item.
type emptyKey struct{ b *Block }

// onEmpty says whether the call reads the store as holding no key: it found the store empty, and neither it nor another call of the block
// has since written an item, nor has a write of it met one.
func (b *Block) onEmpty(ctx context.Context) bool {
	return b.foundEmpty(ctx) && !b.isSettled()
}

// foundEmpty says whether the call found the store empty and no write of it has met an item since. What it read before another call of
// the block wrote an item may have come from the empty store.
func (b *Block) foundEmpty(ctx context.Context) bool {
	f, _ := ctx.Value(emptyKey{b}).(*atomic.Bool)
	return f != nil && f.Load()
}

// notEmpty takes back that the call found the store empty: a write of it met an item.
func (b *Block) notEmpty(ctx context.Context) {
	if f, ok := ctx.Value(emptyKey{b}).(*atomic.Bool); ok {
		f.Store(false)
	}
}

// gate refuses a call while an import is not finished, and returns the context that the call reads the store under (with an error, the
// one it was given). Once the block is settled it makes no store call. Until then it makes a Query for an item and a Get of the marker,
// and where it found one and no marker, a Get of that item and a Get of the marker again.
func (b *Block) gate(ctx context.Context) (context.Context, error) {
	before := b.settled.Load()
	if before&1 != 0 {
		return ctx, nil
	}
	bounded, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	found, importing, err := b.lookAtStore(bounded)
	switch {
	case ctx.Err() != nil:
		return ctx, ctx.Err()
	case err != nil:
		return ctx, errStore // not known, which is never "no marker"
	case importing:
		return ctx, errImporting
	}
	// A call that a write overtook may have read a key beside a marker, of a store that has been emptied since: a block that is not settled
	// keeps nothing of what its cache holds, whether the store is empty or holds items again. At a start the cache is empty.
	if !b.isSettled() {
		b.cache.discardAll()
	}
	if found {
		b.settle(before)
		return ctx, nil
	}
	empty := &atomic.Bool{}
	empty.Store(true)
	return context.WithValue(ctx, emptyKey{b}, empty), nil
}

// lookAtStore says whether the store holds an item and whether the marker is there. The order is what makes remembering safe: first an item,
// then the marker, then that item again, then the marker again. An import that finished between the first two is read whole by what
// follows. An Abort that took the item away before the marker was read leaves no item at the third look, and the store is looked at again,
// unless another import has written the same item by then: its marker is there at the fourth look.
func (b *Block) lookAtStore(ctx context.Context) (found, importing bool, err error) {
	for range gateLooks {
		key, err := b.findItem(ctx)
		if err != nil {
			return false, false, err
		}
		if importing, err = marker.Present(ctx, b.opts.Items, b.opts.KeyPrefix); err != nil || importing || key == nil {
			return false, importing, err
		}
		_, err = b.opts.Items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: key, Linearizable: true}))
		switch {
		case err == nil:
			importing, err = marker.Present(ctx, b.opts.Items, b.opts.KeyPrefix)
			return err == nil && !importing, importing, err
		case connect.CodeOf(err) != connect.CodeNotFound:
			return false, false, err
		}
	}
	return false, false, errStore
}

// findItem is the key of an item under the prefix that is not the import's own (the marker, and what lies under it), or nil.
func (b *Block) findItem(ctx context.Context) ([]byte, error) {
	own := string(marker.Key(b.opts.KeyPrefix))
	var token []byte
	for range gatePages {
		res, err := b.opts.Items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
			Prefix: []byte(b.opts.KeyPrefix), PageSize: gatePage, PageToken: token, Linearizable: true,
		}))
		if err != nil {
			return nil, err
		}
		for _, it := range res.Msg.GetItems() {
			if k := string(it.GetKey()); k != own && !strings.HasPrefix(k, own+"/") {
				return it.GetKey(), nil
			}
		}
		if token = res.Msg.GetNextPageToken(); len(token) == 0 {
			return nil, nil
		}
	}
	return nil, errStore
}

// unsettle is for a write that met the marker: the store was emptied, or an import is at work on it. The next call passes the gate again,
// and the block keeps no data key, no current generation, nothing of an open or a make under way and nothing of the seals it reserved,
// which are counted in the store as it was. It waits for no call that is using a key: the caller may be one, and may be the one that
// reserves.
func (b *Block) unsettle() {
	for {
		// The next count, not settled.
		if v := b.settled.Load(); b.settled.CompareAndSwap(v, (v|1)+1) {
			break
		}
	}
	b.staleKeys(func(keyRef) bool { return true })
	b.cache.discardAll()
	b.dropAllBudgets()
}

// create is the write of a first make, of a reservation of seals and of a mark. It answers as transact does. A settled block reads the
// marker and writes with no condition on it; a marker that appears between the two, in a store that was emptied while the instance ran,
// is not seen: every instance is stopped before a store is emptied.
func (b *Block) create(ctx context.Context, req *storev1alpha1.TransactRequest) (*connect.Response[storev1alpha1.TransactResponse], error) {
	if !b.isSettled() {
		return b.transact(ctx, req)
	}
	importing, err := marker.Present(ctx, b.opts.Items, b.opts.KeyPrefix)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, errStore // not known, which is never "no marker"
	case importing:
		b.unsettle()
		return nil, errImporting
	}
	res, err := b.opts.Items.Transact(ctx, connect.NewRequest(req))
	if err != nil && aborted(err) {
		b.notEmpty(ctx) // a condition met an item
	}
	return res, err
}

// transact is a write or a delete that holds the condition that no import is unfinished. The answer is errImporting when one is, or when
// that condition was the only one and did not hold; any other error is the store's.
func (b *Block) transact(ctx context.Context, req *storev1alpha1.TransactRequest) (*connect.Response[storev1alpha1.TransactResponse], error) {
	own := len(req.Conditions)
	req.Conditions = append(req.Conditions, &storev1alpha1.Condition{Key: marker.Key(b.opts.KeyPrefix), Expect: &storev1alpha1.Condition_Absent{Absent: true}})
	before := b.settled.Load()
	res, err := b.opts.Items.Transact(ctx, connect.NewRequest(req))
	switch {
	case err == nil:
		if len(req.GetPuts()) > 0 {
			// There was no marker when the item was written, and with the item there no import starts any more.
			b.settle(before)
		}
		return res, nil
	case !aborted(err):
		return nil, err
	}
	importing, perr := marker.Present(ctx, b.opts.Items, b.opts.KeyPrefix)
	switch {
	case perr != nil:
		return nil, perr
	case importing, own == 0:
		b.unsettle()
		return nil, errImporting
	}
	b.notEmpty(ctx) // a condition met an item
	return nil, err
}

// aborted says whether a Transact was refused by a condition, so that nothing of it was applied.
func aborted(err error) bool {
	r, ok := refusal.Reason(err)
	return ok && r == "version" && connect.CodeOf(err) == connect.CodeAborted
}

// tooLarge says whether the store refused a Transact for its size, so that nothing of it was applied.
func tooLarge(err error) bool {
	r, ok := refusal.Reason(err)
	return ok && r == "batch" && connect.CodeOf(err) == connect.CodeInvalidArgument
}

// keyReads is the store as the block reads the items of data keys: under a call that found it empty it answers that nothing is there,
// whatever was written since, so that an import that starts after the gate is not read half. The other reads, and every write, go to the
// store itself.
type keyReads struct {
	storev1alpha1connect.ItemServiceClient
	b *Block
}

func (r keyReads) Get(ctx context.Context, req *connect.Request[storev1alpha1.ItemGetRequest]) (*connect.Response[storev1alpha1.ItemGetResponse], error) {
	if r.b.onEmpty(ctx) {
		return nil, connect.NewError(connect.CodeNotFound, errNoKey)
	}
	return r.ItemServiceClient.Get(ctx, req)
}

func (r keyReads) Query(ctx context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	if r.b.onEmpty(ctx) {
		return connect.NewResponse(&storev1alpha1.QueryResponse{}), nil
	}
	return r.ItemServiceClient.Query(ctx, req)
}
