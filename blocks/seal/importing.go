package seal

// The block beside an import of a file of wraps (package wrapsfile, record 0103; docs/seal-block.md, "While a store is imported").
//
// The import keeps one item, the marker, under the prefix from before it looks at the store until the store holds what the file gives.
// The block takes three steps. A call that opens, makes, rotates, rewraps, marks or erases a key first passes the gate, which refuses it
// while the marker is there. The block remembers "no import" only when it first found an item under the prefix and then read the marker
// as absent: an import starts on an empty store alone, so none starts on this one any more. On an empty store it remembers nothing, and
// the call reads the store as holding no key. Every transaction that writes or deletes anything holds the condition that the marker is
// absent.

import (
	"context"
	"errors"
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

// emptyPages bounds the pages that the gate reads to find one item.
const emptyPages = 100

// emptyKey is the key of the context value of a call that found the store empty. The value is the block's flag of that call, which is
// taken back when a write of the call meets an item.
type emptyKey struct{ b *Block }

// onEmpty says whether the call reads the store as holding no key: it found the store empty, and neither it nor another call of the block
// has since written an item, nor has a write of it met one.
func (b *Block) onEmpty(ctx context.Context) bool {
	f, _ := ctx.Value(emptyKey{b}).(*atomic.Bool)
	return f != nil && f.Load() && !b.settled.Load()
}

// notEmpty takes back that the call found the store empty: a write of it met an item.
func (b *Block) notEmpty(ctx context.Context) {
	if f, ok := ctx.Value(emptyKey{b}).(*atomic.Bool); ok {
		f.Store(false)
	}
}

// gate refuses a call while an import is not finished, and returns the context that the call reads the store under (with an error, the
// one it was given). Once the block has found an item and no marker, or has written an item, it makes no store call. Until then it makes
// two: a Query for an item, and then a Get of the marker.
func (b *Block) gate(ctx context.Context) (context.Context, error) {
	if b.settled.Load() {
		return ctx, nil
	}
	bounded, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	// The order is what makes remembering safe: an import that finished between the two is read whole by what follows.
	found, err := b.holdsItem(bounded)
	var importing bool
	if err == nil {
		importing, err = marker.Present(bounded, b.opts.Items, b.opts.KeyPrefix)
	}
	switch {
	case ctx.Err() != nil:
		return ctx, ctx.Err()
	case err != nil:
		return ctx, errStore // not known, which is never "no marker"
	case importing:
		return ctx, errImporting
	case found:
		b.settled.Store(true)
		return ctx, nil
	}
	empty := &atomic.Bool{}
	empty.Store(true)
	return context.WithValue(ctx, emptyKey{b}, empty), nil
}

// holdsItem says whether the store holds an item under the prefix other than the marker's own. Any other counts, also one that an import
// keeps beside its marker: the marker is read after it.
func (b *Block) holdsItem(ctx context.Context) (bool, error) {
	var token []byte
	for range emptyPages {
		res, err := b.opts.Items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
			Prefix: []byte(b.opts.KeyPrefix), PageSize: 2, PageToken: token, Linearizable: true,
		}))
		if err != nil {
			return false, err
		}
		for _, it := range res.Msg.GetItems() {
			if string(it.GetKey()) != string(marker.Key(b.opts.KeyPrefix)) {
				return true, nil
			}
		}
		if token = res.Msg.GetNextPageToken(); len(token) == 0 {
			return false, nil
		}
	}
	return false, errStore
}

// transact is the one way the block writes and deletes: a Transact with the condition that no import is unfinished. The answer is
// errImporting when one is, or when that condition was the only one and did not hold; any other error is the store's.
func (b *Block) transact(ctx context.Context, req *storev1alpha1.TransactRequest) (*connect.Response[storev1alpha1.TransactResponse], error) {
	own := len(req.Conditions)
	req.Conditions = append(req.Conditions, &storev1alpha1.Condition{Key: marker.Key(b.opts.KeyPrefix), Expect: &storev1alpha1.Condition_Absent{Absent: true}})
	res, err := b.opts.Items.Transact(ctx, connect.NewRequest(req))
	switch {
	case err == nil:
		if len(req.GetPuts()) > 0 {
			// There was no marker when the item was written, and with the item there no import starts any more.
			b.settled.Store(true)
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
