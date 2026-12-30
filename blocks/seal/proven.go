package seal

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal/internal/wrap"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// What comes from the store is data, never a proof (docs/seal-block.md, "Proven wraps"). A proven wrap is opened only with the public key
// of a maker that the block takes from trusted input, so an item that nobody with such a key made is never used.

// errUntrusted says that the wrap of a data key for this instance does not prove its maker.
var errUntrusted = errors.New("seal: the wrap does not prove its maker")

// errExhausted says that a line has no generation above its current one.
var errExhausted = errors.New("seal: the line has no generation left")

const (
	// maxSkipped is the most generations, untrusted or marked compromised, that a walk goes past before it refuses.
	maxSkipped = 32
	// sharedSecretLen is the length of the x-coordinate of a P-384 point: what Ecdh answers.
	sharedSecretLen = 48
)

// agree asks the key port for the ECDH of the wrapping key with a peer's public key. The caller clears the secret. It is never kept: the
// secret of this instance's key and a recipient's is the same for every wrap between them.
func (b *Block) agree(ctx context.Context, peer []byte) ([]byte, error) {
	res, err := b.opts.Keys.Ecdh(ctx, connect.NewRequest(&keyv1alpha1.EcdhRequest{Purpose: b.opts.WrappingPurpose, PeerPublic: peer}))
	if err != nil {
		return nil, errKeyPort
	}
	secret := res.Msg.GetSharedSecret()
	if len(secret) != sharedSecretLen {
		clear(secret)
		return nil, fmt.Errorf("%w: a shared secret of another length", errKeyPort)
	}
	return secret, nil
}

// maker returns the trusted public key of a maker's label: this instance's own, a listed recipient's or a former maker's. It is nil for a
// label that none of them has.
func (b *Block) maker(ctx context.Context, label string) (*ecdh.PublicKey, error) {
	if label == b.recipient {
		return b.wrapping, nil
	}
	var listed []*ecdh.PublicKey
	if b.opts.Recipients != nil {
		var err error
		if listed, err = b.askRecipients(ctx); err != nil {
			return nil, err
		}
	}
	for _, keys := range [][]*ecdh.PublicKey{listed, b.opts.FormerMakers} {
		for _, k := range keys {
			if k != nil && k.Curve() == ecdh.P384() && recipientLabel(k) == label {
				return k, nil
			}
		}
	}
	return nil, nil
}

// unwrapProven opens a proven wrap addressed to this instance. errUntrusted when it does not prove its maker; a port that fails is not
// that. Bytes that did not open under a maker that was known are not asked of the key port again for a while (rememberClosed).
func (b *Block) unwrapProven(ctx context.Context, ref keyRef, item wrapItem) ([]byte, error) {
	w := item.wrap
	if w.GetPurpose() != ref.purpose || w.GetGeneration() != ref.generation || w.GetRecipient() != b.recipient || w.GetMaker() == "" {
		return nil, errUntrusted
	}
	if _, err := wrap.ParsePublic(w.GetEphemeralPublic()); err != nil {
		return nil, errUntrusted
	}
	pub, err := b.maker(ctx, w.GetMaker())
	if err != nil {
		return nil, err
	}
	if pub == nil {
		return nil, errUntrusted
	}
	f := found{ref: ref, digest: item.digest}
	if b.didNotOpen(f) {
		return nil, errUntrusted
	}
	ze, err := b.agree(ctx, w.GetEphemeralPublic())
	if err != nil {
		return nil, err
	}
	defer clear(ze)
	zs, err := b.agree(ctx, pub.Bytes())
	if err != nil {
		return nil, err
	}
	defer clear(zs)
	parties := wrap.Parties{Maker: w.GetMaker(), MakerPublic: pub, RecipientPublic: b.wrapping}
	key, err := wrap.OpenProven(b.wrapContext(ref, b.recipient), parties, w.GetEphemeralPublic(), ze, zs, w.GetWrappedKey())
	if err != nil {
		b.rememberClosed(f, b.opts.CacheTTL)
		return nil, errUntrusted
	}
	return key, nil
}

// currentProven returns the current generation of a line of proven wraps: from the highest down, the first whose wrap for this instance
// proves its maker, or that has wraps and none for this instance, or that has an untrusted wrap for this instance and wraps for others
// (the use of the key then refuses the last two, as in the first form). It is 0 when there is none. A generation that has nothing but an
// untrusted wrap for this instance is skipped, at most maxSkipped of them. A generation that is refused for its untrusted wrap is not
// cached, so the next call reads the store again and sees a repair or another instance's rotation. A cached key that the listed wrap of
// this instance is not the one of is not counted: the wrap is opened as one that was never opened.
func (b *Block) currentProven(ctx context.Context, l line) (uint32, error) {
walk:
	for range 3 {
		before := b.cache.seen(l)
		wraps, err := b.listWraps(ctx, l.proven, b.linePrefix(l))
		if err != nil {
			return 0, err
		}
		own, others := map[uint32]bool{}, map[uint32]bool{}
		mine := map[uint32]wrapItem{}
		for _, w := range wraps {
			own[w.ref.generation] = own[w.ref.generation] || w.recipient == b.recipient
			others[w.ref.generation] = others[w.ref.generation] || w.recipient != b.recipient
			if w.recipient == b.recipient {
				mine[w.ref.generation] = w
			}
		}
		gens := make([]uint32, 0, len(own))
		for g := range own {
			gens = append(gens, g)
		}
		slices.Sort(gens)
		slices.Reverse(gens)
		skipped := 0
		for _, g := range gens {
			ref := l.at(g)
			err := error(nil)
			if own[g] {
				e := b.cache.get(ref)
				if e != nil && !bytes.Equal(wrapID(mine[g].wrap), e.from) {
					b.staleKeys(func(r keyRef) bool { return r == ref })
					b.cache.discard(ref)
					e = nil
				}
				// A key below a generation that was passed over, cached before with no mark: the mark is read once before it is used.
				if e != nil && skipped > 0 && !e.compromised {
					marked, err := b.readMark(ctx, ref)
					if err != nil {
						return 0, err
					}
					if marked {
						b.staleKeys(func(r keyRef) bool { return r == ref })
						b.cache.discard(ref)
						e = nil // opened again, with its mark
					}
				}
				if e == nil {
					_, err = b.openShared(ctx, ref)
				}
			}
			switch {
			case err == nil, errors.Is(err, errNotWrapped):
				b.checkCurrent(ctx, l, before, g, own[g])
				b.cache.setGeneration(l, g)
				return g, nil
			case errors.Is(err, errUntrusted) && others[g]:
				b.checkCurrent(ctx, l, before, g, own[g])
				return g, nil
			case errors.Is(err, errUntrusted):
				if skipped++; skipped > maxSkipped {
					return 0, errUntrusted
				}
			case errors.Is(err, errNoKey):
			case errors.Is(err, errKeyStale):
				continue walk
			default:
				return 0, err
			}
		}
		b.checkCurrent(ctx, l, before, 0, false)
		return 0, nil
	}
	return 0, errKeyStale
}

// makeAt makes the data key of the generation from of a line, or finds it made. A generation that an untrusted item takes, and a number
// with no key that is marked compromised, is passed over for the next one; under the root, one with an item that does not open and every
// marked one. It returns the generation.
//
// A make that a drop overtook after it wrote or found the key's wraps (errNotKept) has made the generation: the key is in the store and
// only not in this instance's cache, so the caller goes on and the next call opens the key from its wrap. Answering a failure there would
// make the host's retry of a rotation rotate a second time.
func (b *Block) makeAt(ctx context.Context, l line, from uint32) (uint32, error) {
	unlock, err := b.makeLocks.lock(ctx, l)
	if err != nil {
		return 0, err
	}
	defer unlock()
	skipped := 0
	for g := from; ; g++ {
		// Under the root a number that is marked is passed over, whether it has a data key or not.
		pass := false
		if b.underRoot() {
			if pass, err = b.readMarkBounded(ctx, l.at(g)); err != nil {
				return 0, err
			}
		}
		if !pass {
			_, err = b.makeLocked(ctx, l.at(g))
			switch {
			case err == nil, errors.Is(err, errNotKept):
				return g, nil
			case !errors.Is(err, errUntrusted) && !errors.Is(err, errCompromised) && !errors.Is(err, errRootBlob):
				return 0, err
			}
		}
		if skipped++; skipped > maxSkipped {
			if b.underRoot() {
				return 0, errRootSkipped
			}
			return 0, err
		}
		if g == math.MaxUint32 {
			return 0, errExhausted
		}
	}
}

// soleRecipient says whether this instance is the only recipient.
func (b *Block) soleRecipient(ctx context.Context) (bool, error) {
	recips, err := b.recipients(ctx)
	if err != nil {
		return false, err
	}
	return len(recips) == 1, nil
}

// replaceUntrusted makes the key of a generation that the caller names (a purpose with CallerGeneration) over an untrusted item: there is
// no other generation to move to. It does so only when this instance is the only recipient; with several, the item may be the wrap of a
// node that left the list, and writing over it would lose the data, so it is refused. The write is guarded by the version of the item that
// was found untrusted.
func (b *Block) replaceUntrusted(ctx context.Context, ref keyRef) error {
	sole, err := b.soleRecipient(ctx)
	if err != nil {
		return err
	}
	if !sole {
		return errUntrusted
	}
	unlock, err := b.makeLocks.lock(ctx, ref.line())
	if err != nil {
		return err
	}
	defer unlock()
	ctx, cancel := context.WithTimeoutCause(ctx, b.bound, errOwnTimeout)
	defer cancel()
	stale := &atomic.Bool{}
	b.flightMu.Lock()
	b.makes[ref] = stale
	b.flightMu.Unlock()
	defer func() {
		b.flightMu.Lock()
		delete(b.makes, ref)
		b.flightMu.Unlock()
	}()
	// A number that is marked compromised gets no key, over an item or not. The mark is read after the registration, as a make reads it.
	marked, err := b.readMark(ctx, ref)
	if err != nil {
		return err
	}
	if marked {
		return errCompromised
	}
	for range wrapAttempts {
		there, ok, err := b.getWrap(ctx, ref, b.recipient)
		if err != nil {
			return err
		}
		if !ok {
			return nil // it went: the caller's make creates it
		}
		old, err := b.unwrapProven(ctx, ref, there)
		if !errors.Is(err, errUntrusted) {
			clear(old)
			return err // another call replaced it (nil), or a port failed
		}
		key := make([]byte, wrap.DataKeyLen)
		if _, err := rand.Read(key); err != nil {
			return fmt.Errorf("seal: random: %w", err)
		}
		it, err := b.wrapFor(ctx, ref, recipient{label: b.recipient, pub: b.wrapping}, key)
		if err != nil {
			clear(key)
			return fmt.Errorf("seal: wrap: %w", err)
		}
		v, err := proto.Marshal(it.wrap)
		if err != nil {
			clear(key)
			return err
		}
		k := []byte(b.wrapKey(ref, b.recipient))
		_, err = b.opts.Items.Transact(ctx, connect.NewRequest(&storev1alpha1.TransactRequest{
			Conditions: []*storev1alpha1.Condition{{Key: k, Expect: &storev1alpha1.Condition_Version{Version: there.version}}},
			Puts:       []*storev1alpha1.Put{{Key: k, Value: v}},
		}))
		if err != nil {
			clear(key)
			if r, _ := refusal.Reason(err); connect.CodeOf(err) == connect.CodeAborted && r == "version" {
				continue
			}
			return errStore
		}
		b.observe(ctx, Event{Action: EventMake, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Count: 1})
		b.observe(ctx, Event{Action: EventWrap, Purpose: ref.purpose, Scope: ref.scope, Generation: ref.generation, Recipient: b.recipient})
		// A key that cannot be kept is opened from its wrap by the caller.
		if _, err := b.putOpened(ctx, ref, key, wrapID(it.wrap), stale.Load); err != nil && !errors.Is(err, errKeyStale) {
			return err
		}
		return nil
	}
	return errWrapBusy
}
