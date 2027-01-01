package seal

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/marker"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// The wraps are items of the store port (docs/seal-block.md, "Wraps in the store"):
//
//	<prefix>wrap2/<scope>/<purpose>/<generation>/<recipient>  ->  DataKeyWrap, a proven wrap
//	<prefix>wrap/<scope>/<purpose>/<generation>/<recipient>   ->  DataKeyWrap, the first form
//
// with "-" for the installation's own scope. The value is already ciphertext. The two forms number their generations apart.

// errTaken is a create that found the key in use: another instance made the data key, or wrote the wrap, first.
var errTaken = errors.New("seal: the wrap exists")

// errChanged is a guarded delete whose guard no longer held: the wrap that it protects was changed or removed since it was listed.
var errChanged = errors.New("seal: the wrap changed")

// errStore is a store call that failed for another reason than the contract's answers.
var errStore = errors.New("seal: the store failed")

// maxDeletes is the most deletes the block puts in one Transact: the strictest driver of the port (DynamoDB) takes 100 writes, and the
// condition on the marker of an import (transact) is one of them.
const maxDeletes = 99

func scopePart(scope string) string {
	if scope == "" {
		return "-"
	}
	return scope
}

// formed is a kind of item as the form of its key names it: the items of proven wraps and of their generations have names of their own.
func formed(kind string, proven bool) string {
	if proven {
		return kind + "2"
	}
	return kind
}

func (b *Block) wrapsPrefix(proven bool) string {
	return b.opts.KeyPrefix + formed("wrap", proven) + "/"
}

func (b *Block) linePrefix(l line) string {
	return b.wrapsPrefix(l.proven) + scopePart(l.scope) + "/" + l.purpose + "/"
}

func (b *Block) wrapKey(ref keyRef, recipient string) string {
	return b.linePrefix(ref.line()) + strconv.FormatUint(uint64(ref.generation), 10) + "/" + recipient
}

// wrapItem is a wrap with its reference and recipient, as listed.
type wrapItem struct {
	ref       keyRef
	recipient string
	wrap      *sealv1alpha1.DataKeyWrap
	version   uint64            // the item's version as listed; 0 for a wrap that was not listed
	digest    [sha256.Size]byte // of the item's whole value, as listed
}

// parseWrapKey reads a key under the wraps prefix of a form. It is false for a key the block did not write.
func (b *Block) parseWrapKey(key string, proven bool) (keyRef, string, bool) {
	rest, ok := strings.CutPrefix(key, b.wrapsPrefix(proven))
	if !ok {
		return keyRef{}, "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 4 {
		return keyRef{}, "", false
	}
	ref, ok := parseRef(parts[:3], proven)
	if !ok {
		return keyRef{}, "", false
	}
	return ref, parts[3], true
}

// parseRef reads the scope, purpose and generation of an item's key. The block writes each in one way only: an installation's own scope
// as "-", never as nothing, and a generation as its plain number. Another spelling is not its item: it would be a second name for one key.
func parseRef(parts []string, proven bool) (keyRef, bool) {
	scope, purpose := parts[0], parts[1]
	g, err := strconv.ParseUint(parts[2], 10, 32)
	if scope == "" || purpose == "" || err != nil || g == 0 || strconv.FormatUint(g, 10) != parts[2] {
		return keyRef{}, false
	}
	if scope == "-" {
		scope = ""
	}
	return keyRef{scope: scope, purpose: purpose, generation: uint32(g), proven: proven}, true
}

// getWrap reads the wrap of ref for a recipient; found is false when there is none. An item of a proven wrap that does not decode is
// answered as an empty wrap, which proves no maker.
func (b *Block) getWrap(ctx context.Context, ref keyRef, recipient string) (item wrapItem, found bool, err error) {
	res, err := b.items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte(b.wrapKey(ref, recipient)), Linearizable: true}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return wrapItem{}, false, nil
		}
		return wrapItem{}, false, errStore
	}
	w := &sealv1alpha1.DataKeyWrap{}
	if err := proto.Unmarshal(res.Msg.GetItem().GetValue(), w); err != nil {
		if !ref.proven {
			return wrapItem{}, false, errUnopened
		}
		w = &sealv1alpha1.DataKeyWrap{}
	}
	return wrapItem{ref: ref, recipient: recipient, wrap: w, version: res.Msg.GetItem().GetVersion(), digest: sha256.Sum256(res.Msg.GetItem().GetValue())}, true, nil
}

// listWraps lists the wraps of a form under a key prefix, page by page, at linearizable reads, so a wrap that another instance has just
// written is seen. A proven item that does not decode is listed with an empty wrap, so that its generation counts as taken.
func (b *Block) listWraps(ctx context.Context, proven bool, prefix string) ([]wrapItem, error) {
	var out []wrapItem
	var token []byte
	for range 100_000 {
		res, err := b.items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{
			Prefix: []byte(prefix), PageSize: 500, PageToken: token, Linearizable: true,
		}))
		if err != nil {
			return nil, errStore
		}
		for _, it := range res.Msg.GetItems() {
			ref, recipient, ok := b.parseWrapKey(string(it.GetKey()), proven)
			if !ok {
				continue
			}
			w := &sealv1alpha1.DataKeyWrap{}
			if proto.Unmarshal(it.GetValue(), w) != nil {
				if !proven {
					continue
				}
				w = &sealv1alpha1.DataKeyWrap{}
			}
			out = append(out, wrapItem{ref: ref, recipient: recipient, wrap: w, version: it.GetVersion(), digest: sha256.Sum256(it.GetValue())})
		}
		token = res.Msg.GetNextPageToken()
		if len(token) == 0 {
			return out, nil
		}
	}
	return nil, errStore
}

// createWraps writes the wraps of one data key with conditional creates, all or none. errTaken when one of them exists, and, for a call
// that found the store empty, when any wrap is at their number.
//
// Such a call read no wrap, and its write holds only that these recipients have none there. Another instance that wraps for others, or an
// import, may have written at the number since, so it is looked at once more, just before the write.
func (b *Block) createWraps(ctx context.Context, items []wrapItem) error {
	if b.foundEmpty(ctx) {
		if err := b.lookAtNumber(ctx, items[0].ref); err != nil {
			return err
		}
	}
	req := &storev1alpha1.TransactRequest{}
	for _, it := range items {
		v, err := proto.Marshal(it.wrap)
		if err != nil {
			return err
		}
		k := []byte(b.wrapKey(it.ref, it.recipient))
		req.Conditions = append(req.Conditions, &storev1alpha1.Condition{Key: k, Expect: &storev1alpha1.Condition_Absent{Absent: true}})
		req.Puts = append(req.Puts, &storev1alpha1.Put{Key: k, Value: v})
	}
	if _, err := b.create(ctx, req); err != nil {
		switch {
		case errors.Is(err, errImporting):
			return err
		case aborted(err):
			return errTaken
		case tooLarge(err):
			return errBatch
		}
		return errStore
	}
	return nil
}

// lookAtNumber is errTaken when the store holds a wrap at the number of ref. What is there may be of an import, which writes its marker
// before its wraps: with the marker there it is errImporting, and the call does not go on to open it.
func (b *Block) lookAtNumber(ctx context.Context, ref keyRef) error {
	prefix := b.linePrefix(ref.line()) + strconv.FormatUint(uint64(ref.generation), 10) + "/"
	res, err := b.opts.Items.Query(ctx, connect.NewRequest(&storev1alpha1.QueryRequest{Prefix: []byte(prefix), PageSize: 1, Linearizable: true}))
	if err != nil {
		return errStore
	}
	if len(res.Msg.GetItems()) == 0 {
		return nil
	}
	importing, err := marker.Present(ctx, b.opts.Items, b.opts.KeyPrefix)
	switch {
	case err != nil:
		return errStore // not known, which is never "no marker"
	case importing:
		b.unsettle()
		return errImporting
	}
	b.notEmpty(ctx)
	return errTaken
}

// createGuarded writes wraps of one data key with conditional creates, all or none, in one transaction whose first condition is that
// own, this instance's wrap of the key, is still at the version it was listed at. With again, that own wrap is written over in the same
// transaction, and the version it then has is returned (else own's). errTaken when any condition fails, the guard or a create (the caller
// reads the key's wraps again to tell which: wrapMissing).
func (b *Block) createGuarded(ctx context.Context, own wrapItem, again *wrapItem, items []wrapItem) (uint64, error) {
	ownKey := []byte(b.wrapKey(own.ref, own.recipient))
	req := &storev1alpha1.TransactRequest{Conditions: []*storev1alpha1.Condition{{
		Key: ownKey, Expect: &storev1alpha1.Condition_Version{Version: own.version},
	}}}
	if again != nil {
		v, err := proto.Marshal(again.wrap)
		if err != nil {
			return 0, err
		}
		req.Puts = append(req.Puts, &storev1alpha1.Put{Key: ownKey, Value: v})
	}
	for _, it := range items {
		v, err := proto.Marshal(it.wrap)
		if err != nil {
			return 0, err
		}
		k := []byte(b.wrapKey(it.ref, it.recipient))
		req.Conditions = append(req.Conditions, &storev1alpha1.Condition{Key: k, Expect: &storev1alpha1.Condition_Absent{Absent: true}})
		req.Puts = append(req.Puts, &storev1alpha1.Put{Key: k, Value: v})
	}
	res, err := b.transact(ctx, req)
	if err != nil {
		switch {
		case errors.Is(err, errImporting):
			return 0, err
		case aborted(err):
			return 0, errTaken
		case tooLarge(err):
			return 0, errBatch
		}
		return 0, errStore
	}
	if again != nil {
		for _, it := range res.Msg.GetItems() {
			if string(it.GetKey()) == string(ownKey) {
				return it.GetVersion(), nil
			}
		}
		return 0, errStore
	}
	return own.version, nil
}

// deleteWraps removes wraps, in batches the strictest driver takes. It returns how many it removed before a failure.
func (b *Block) deleteWraps(ctx context.Context, items []wrapItem) (int, error) {
	done := 0
	for start := 0; start < len(items); start += maxDeletes {
		batch := items[start:min(start+maxDeletes, len(items))]
		req := &storev1alpha1.TransactRequest{}
		for _, it := range batch {
			req.Deletes = append(req.Deletes, &storev1alpha1.Delete{Key: []byte(b.wrapKey(it.ref, it.recipient))})
		}
		if _, err := b.transact(ctx, req); err != nil {
			if errors.Is(err, errImporting) {
				return done, err
			}
			return done, errStore
		}
		done += len(batch)
	}
	return done, nil
}

// foreign is the wraps of a data key that are to go, with the wrap of this instance that guards them.
type foreign struct {
	own     wrapItem   // this instance's wrap of the key, as listed
	victims []wrapItem // the wraps of other recipients
}

// deleteForeign removes the wraps of recipients that are no longer listed, each key's group guarded by a condition that this instance's own
// wrap of the key is still at the version that was listed: the transaction applies only while the wrap that this instance opens the key
// from is there, so a key is never left with none. A group whose guard fails (the key was erased or made again meanwhile) is skipped; the
// next pass looks at it again. Groups share a transaction, at most maxDeletes operations in it, conditions included. It returns the wraps
// that were removed, for the host's facts and its count.
func (b *Block) deleteForeign(ctx context.Context, groups []foreign) ([]wrapItem, error) {
	var gone []wrapItem
	var batch []foreign
	size := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		defer func() { batch, size = nil, 0 }()
		done, err := b.deleteGuarded(ctx, batch)
		if errors.Is(err, errChanged) && len(batch) > 1 {
			// One guard failed and the transaction applied nothing: find which, by a transaction for each group.
			for _, g := range batch {
				d, err := b.deleteGuarded(ctx, []foreign{g})
				if err != nil && !errors.Is(err, errChanged) {
					return err
				}
				gone = append(gone, d...)
			}
			return nil
		}
		gone = append(gone, done...)
		if errors.Is(err, errChanged) {
			return nil
		}
		return err
	}
	for _, g := range groups {
		// A group that alone is more than a transaction takes is cut into pieces, each with the guard.
		for len(g.victims) > 0 {
			n := min(len(g.victims), maxDeletes-1)
			piece := foreign{own: g.own, victims: g.victims[:n]}
			g.victims = g.victims[n:]
			if size+1+n > maxDeletes {
				if err := flush(); err != nil {
					return gone, err
				}
			}
			batch = append(batch, piece)
			size += 1 + n
		}
	}
	err := flush()
	return gone, err
}

// deleteGuarded is one transaction of the guarded deletes of its groups: errChanged when a guard failed, with nothing applied.
func (b *Block) deleteGuarded(ctx context.Context, groups []foreign) ([]wrapItem, error) {
	req := &storev1alpha1.TransactRequest{}
	var gone []wrapItem
	for _, g := range groups {
		req.Conditions = append(req.Conditions, &storev1alpha1.Condition{
			Key: []byte(b.wrapKey(g.own.ref, g.own.recipient)), Expect: &storev1alpha1.Condition_Version{Version: g.own.version},
		})
		for _, v := range g.victims {
			req.Deletes = append(req.Deletes, &storev1alpha1.Delete{Key: []byte(b.wrapKey(v.ref, v.recipient))})
			gone = append(gone, v)
		}
	}
	if _, err := b.transact(ctx, req); err != nil {
		switch {
		case errors.Is(err, errImporting):
			return nil, err
		case aborted(err):
			return nil, errChanged
		}
		return nil, errStore
	}
	return gone, nil
}
