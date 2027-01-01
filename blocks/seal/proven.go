package seal

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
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

// sharedSecretLen is the length of the x-coordinate of a P-384 point: what Ecdh answers.
const sharedSecretLen = 48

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

// makerLabels are the labels of the listed recipients and of the former makers, from one read of the list: with this instance's own, the
// makers that maker finds.
func (b *Block) makerLabels(ctx context.Context) (map[string]bool, error) {
	var listed []*ecdh.PublicKey
	if b.opts.Recipients != nil {
		var err error
		if listed, err = b.askRecipients(ctx); err != nil {
			return nil, err
		}
	}
	labels := map[string]bool{}
	for _, keys := range [][]*ecdh.PublicKey{listed, b.opts.FormerMakers} {
		for _, k := range keys {
			if k != nil && k.Curve() == ecdh.P384() {
				labels[recipientLabel(k)] = true
			}
		}
	}
	return labels, nil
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
		b.rememberClosed(f, forever)
		return nil, errUntrusted
	}
	return key, nil
}

// soleRecipient says whether this instance is the only recipient.
func (b *Block) soleRecipient(ctx context.Context) (bool, error) {
	recips, err := b.recipients(ctx)
	if err != nil {
		return false, err
	}
	return len(recips) == 1, nil
}

// replaceUntrusted makes the key of a generation that the caller names (a purpose with CallerGeneration and ReplaceUntrusted) over an
// untrusted item: there is no other generation to move to. It does so only when this instance is the only recipient; with several, the
// item may be the wrap of a node that left the list, and writing over it would lose the data, so it is refused. The write is guarded by
// the version of the item that was found untrusted.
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
