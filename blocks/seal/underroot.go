package seal

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/wrap"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// With DataKeysUnderRoot the data key of a scope, purpose and generation is one blob under the root of the data keys (record 0099,
// docs/seal-block.md, "Data keys under the root"):
//
//	<prefix>rootkey/<scope>/<purpose>/<generation>  ->  RootDataKey
//
// with "-" for the installation's own scope, and the counters and marks of those generations under rootcount/ and rootmark/. The items
// of wrapped data keys have other names and are not read, so the two number their generations apart. An item is only ever created, never
// written over. The root binds a blob to its context, so a blob moved to another key does not open; who made it, it does not say.

const (
	// rootDomain is the domain field of the context of a data key. It is fixed, so that a key service's policy can name it, and it is not
	// the domain of a signing pair.
	rootDomain = "seal"
	// rootForm is the only form of a stored data key under the root: the blob is the whole of it.
	rootForm = 1
)

// errRootBlob says that the stored item of a data key is not one, or that the root does not open its blob under the key's context.
var errRootBlob = errors.New("seal: the data key does not open under the root")

var (
	// errRootSkipped says that more generations of a line than are passed over do not open or are marked.
	errRootSkipped = fmt.Errorf("%w: more items than are passed over", errRootBlob)
	// errRootLength says that the root opened a blob to something that is not a data key.
	errRootLength = fmt.Errorf("%w: not a data key", errRootBlob)
	// errRootUnproven says that the root does not open the blob of the data key that it has just made.
	errRootUnproven = errors.New("seal: the root does not open the data key that it made")
	// errRootDenied says that the key store refuses the block the call: it answers again when the block's sign-in or the store's policy
	// is put right.
	errRootDenied = errors.New("seal: the key store refuses the call to the root")
)

// maxRootClosedTTL is the most that rootClosedTTL is.
const maxRootClosedTTL = time.Minute

// rootClosedTTL is how long the block holds on to what it saw of an item that the root did not open: CacheTTL, and at most one minute.
// For that time the same bytes are not sent to the root again, and a current generation that was reached by passing over is
// remembered no longer. So an instance soon follows the others when the root opens the item after all.
func (b *Block) rootClosedTTL() time.Duration { return min(b.opts.CacheTTL, maxRootClosedTTL) }

// underRoot says whether the block keeps its data keys under the root.
func (b *Block) underRoot() bool { return b.opts.DataKeys == DataKeysUnderRoot }

func (b *Block) rootPrefix(l line) string {
	return b.opts.KeyPrefix + "rootkey/" + scopePart(l.scope) + "/" + l.purpose + "/"
}

func (b *Block) rootKey(ref keyRef) string {
	return b.rootPrefix(ref.line()) + strconv.FormatUint(uint64(ref.generation), 10)
}

func (b *Block) rootContext(ref keyRef) *keyv1alpha1.EncryptionContext {
	return &keyv1alpha1.EncryptionContext{
		Domain: rootDomain, Installation: b.opts.Installation, Scope: scopePart(ref.scope),
		Purpose: ref.purpose, Generation: uint64(ref.generation),
	}
}

// listRoot lists the keys of the data keys of a line, and their generations.
func (b *Block) listRoot(ctx context.Context, l line) (keys []string, gens []uint32, err error) {
	prefix := b.rootPrefix(l)
	all, err := b.listKeys(ctx, prefix)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range all {
		ref, ok := parseRef([]string{scopePart(l.scope), l.purpose, strings.TrimPrefix(k, prefix)}, false)
		if !ok {
			continue // not an item that the block writes
		}
		keys = append(keys, k)
		gens = append(gens, ref.generation)
	}
	return keys, gens, nil
}

// currentRoot returns the current generation of a line under the root: from the highest down, the first whose item opens. An item that
// the root says does not open is passed over, at most maxSkipped of them, and the host is told of it; a root that does not answer or
// that refuses the call is never passed over. It is 0 when the line has no item, and errRootBlob when it has items and none opens. It
// reads the store and caches what it finds; current looks in the cache first. A generation lower than one held here is told
// (WarningLower).
func (b *Block) currentRoot(ctx context.Context, l line) (uint32, error) {
walk:
	for range 3 {
		before := b.cache.seen(l)
		_, gens, err := b.listRoot(ctx, l)
		if err != nil {
			return 0, err
		}
		slices.Sort(gens)
		slices.Reverse(gens)
		skipped := 0
		for _, g := range gens {
			ref := l.at(g)
			// A cached key counts only while its item is the one it was opened from: it may outlive the current generation, and in that
			// time the line may have been erased and made again, or the item written over.
			read, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
			cached, err := b.cachedHeld(read, ref)
			cancel()
			if err != nil {
				return 0, err
			}
			if cached == nil {
				_, err = b.openShared(ctx, ref)
			}
			switch {
			case err == nil:
				// The block falls back to a key it held before: its mark may have been written since it was read.
				if skipped > 0 && cached != nil && !cached.compromised {
					if err := b.readMarkAgain(ctx, ref); err != nil {
						return 0, err
					}
				}
				b.checkCurrent(ctx, l, before, g, true)
				if skipped > 0 {
					b.cache.setGenerationFor(l, g, b.rootClosedTTL())
				} else {
					b.cache.setGeneration(l, g)
				}
				return g, nil
			case errors.Is(err, errRootBlob):
				if skipped++; skipped > maxSkipped {
					return 0, errRootSkipped
				}
			case errors.Is(err, errNoKey):
			case errors.Is(err, errKeyStale):
				continue walk
			default:
				return 0, err
			}
		}
		if skipped > 0 {
			return 0, errRootBlob
		}
		b.checkCurrent(ctx, l, before, 0, false)
		return 0, nil
	}
	return 0, errKeyStale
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

// rootItemID is the identity (entry.from) of the stored data key of ref as the store holds it now, or nil when there is none.
func (b *Block) rootItemID(ctx context.Context, ref keyRef) ([]byte, error) {
	res, err := b.opts.Items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte(b.rootKey(ref)), Linearizable: true}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, nil
		}
		return nil, errStore
	}
	d := sha256.Sum256(res.Msg.GetItem().GetValue())
	return d[:], nil
}

// openRoot reads the data key of ref and has the root open it, and returns the digest of the item as the key's identity: errNoKey when
// there is no item, errRootBlob (told to the host) when the item does not open.
func (b *Block) openRoot(ctx context.Context, ref keyRef) (key, from []byte, err error) {
	res, err := b.opts.Items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte(b.rootKey(ref)), Linearizable: true}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, nil, errNoKey
		}
		return nil, nil, errStore
	}
	value := res.Msg.GetItem().GetValue()
	item := &sealv1alpha1.RootDataKey{}
	if proto.Unmarshal(value, item) != nil || item.GetForm() != rootForm || len(item.GetBlob()) == 0 || len(item.GetBlob()) > MaxWrappedBlob {
		b.tellUntrusted(ctx, ref)
		return nil, nil, errRootBlob
	}
	digest := sha256.Sum256(value)
	// Bytes that the root did not open are not asked of it again for a while.
	f := found{ref: ref, digest: digest}
	if b.didNotOpen(f) {
		b.tellUntrusted(ctx, ref)
		return nil, nil, errRootBlob
	}
	key, err = b.decryptRoot(ctx, ref, item.GetBlob())
	if err != nil {
		if err == errRootBlob { //nolint:errorlint // only the root's own answer is remembered, not the errors that wrap it
			b.rememberClosed(f, b.rootClosedTTL())
		}
		if errors.Is(err, errRootBlob) {
			b.tellUntrusted(ctx, ref)
		}
		return nil, nil, err
	}
	return key, digest[:], nil
}

// decryptRoot has the root open a blob under the context of ref: errRootBlob when the root says it does not open.
func (b *Block) decryptRoot(ctx context.Context, ref keyRef, blob []byte) ([]byte, error) {
	out, err := b.opts.Keys.Decrypt(ctx, connect.NewRequest(&keyv1alpha1.DecryptRequest{
		Purpose: b.opts.DataRootPurpose, Context: b.rootContext(ref), Blob: blob,
	}))
	if err != nil {
		if r, ok := refusal.Reason(err); ok && r == "blob" && connect.CodeOf(err) == connect.CodeInvalidArgument {
			return nil, errRootBlob
		}
		return nil, rootFailed(ctx, err)
	}
	key := out.Msg.GetPlaintext()
	if err := b.checkDataRoot(out.Msg.GetKeyId()); err != nil {
		clear(key) // the key of another root is not used
		return nil, err
	}
	if len(key) != wrap.DataKeyLen {
		clear(key)
		return nil, errRootLength
	}
	return key, nil
}

// rootFailed is the error of a call to the root that did not give an answer to use: a refusal of the store's policy, the caller's own end
// when that is what ended it, and else a root that is away (the block's own time limit included).
func rootFailed(ctx context.Context, err error) error {
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		return errRootDenied
	}
	if own := ctx.Err(); own != nil && !errors.Is(context.Cause(ctx), errOwnTimeout) {
		return own
	}
	return errRoot
}

// makeRoot makes the data key of ref, which has no item: the root draws the key and gives it with its blob, the root opens the blob once
// to show that it gives the same key back, and the blob is written with a conditional create. A create that loses means another instance made the key first: this one is discarded and the winner's is opened.
func (b *Block) makeRoot(ctx context.Context, ref keyRef, stale func() bool) (*entry, error) {
	res, err := b.opts.Keys.GenerateDataKey(ctx, connect.NewRequest(&keyv1alpha1.GenerateDataKeyRequest{
		Purpose: b.opts.DataRootPurpose, Context: b.rootContext(ref), Spec: "AES-256",
	}))
	if err != nil {
		return nil, rootFailed(ctx, err)
	}
	key := res.Msg.GetPlaintext()
	if err := b.checkDataRoot(res.Msg.GetKeyId()); err != nil {
		clear(key)
		return nil, err
	}
	if len(key) != wrap.DataKeyLen || len(res.Msg.GetBlob()) == 0 || len(res.Msg.GetBlob()) > MaxWrappedBlob {
		clear(key)
		return nil, errRoot
	}
	opened, err := b.decryptRoot(ctx, ref, res.Msg.GetBlob())
	if err != nil {
		clear(key)
		if errors.Is(err, errRootBlob) {
			return nil, errRootUnproven
		}
		return nil, err
	}
	same := subtle.ConstantTimeCompare(opened, key) == 1
	clear(opened)
	if !same {
		clear(key)
		return nil, errRootUnproven
	}
	value, err := proto.Marshal(&sealv1alpha1.RootDataKey{Form: rootForm, Blob: res.Msg.GetBlob()})
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("seal: the data key: %w", err)
	}
	k := []byte(b.rootKey(ref))
	_, err = b.opts.Items.Transact(ctx, connect.NewRequest(&storev1alpha1.TransactRequest{
		Conditions: []*storev1alpha1.Condition{{Key: k, Expect: &storev1alpha1.Condition_Absent{Absent: true}}},
		Puts:       []*storev1alpha1.Put{{Key: k, Value: value}},
	}))
	if err != nil {
		clear(key)
		if r, ok := refusal.Reason(err); !ok || r != "version" || connect.CodeOf(err) != connect.CodeAborted {
			return nil, errStore
		}
		winner, from, err := b.openRoot(ctx, ref)
		if err != nil {
			return nil, err
		}
		return b.putOpened(ctx, ref, winner, from, stale)
	}
	b.observe(ctx, Event{Action: EventMake, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Count: 1})
	digest := sha256.Sum256(value)
	e := b.cache.put(ref, key, digest[:], false, stale)
	if e == nil {
		return nil, errKeyStale
	}
	return e, nil
}

// eraseRoot deletes the data keys under the root of a line, listing and deleting again until a listing finds none, with the counters and
// marks of their generations. It returns how many data keys it deleted.
func (b *Block) eraseRoot(ctx context.Context, l line) (int, error) {
	n := 0
	for range eraseAttempts {
		keys, _, err := b.listRoot(ctx, l)
		if err != nil {
			return n, err
		}
		if len(keys) == 0 {
			return n, b.deleteLineState(ctx, l, "rootcount", "rootmark")
		}
		if err := b.deleteKeys(ctx, keys); err != nil {
			return n, err
		}
		n += len(keys)
	}
	return n, errEraseBusy
}
