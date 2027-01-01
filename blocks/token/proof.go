package token

// The proof of a ring entry (docs/token-block.md, "The proof of an entry"): each entry of a ring carries a keyed hash
// that a caller of the seal block makes, and a wrapped pair that has none yet is proven by its blob. Every read of a ring makes a view of the item: the entries the block
// believes, over which the rules of the ring run. The others stay in the item as they are.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
	"atoom.id/common/age"
	"atoom.id/common/refusal"
)

// Entries says which entries of its rings a block believes. The host declares it; there is no default.
type Entries string

// The two steps of a move to proven entries (docs/token-block.md, "The move").
const (
	// EntriesUnproven believes every entry of the item, as before entries had proofs, and already puts a proof on the entries it can
	// vouch for: those it makes, those that had one, a key that a slot of this node holds, a wrapped pair whose blob the seal block
	// opens, and a revocation.
	EntriesUnproven Entries = "unproven"
	// EntriesProven believes only an entry with a proof. Every other entry is not published, does not verify, does not sign, hides no
	// entry of the same kid and takes no part in the rules of the ring.
	EntriesProven Entries = "proven"
)

// DefaultEntryPurpose is the seal block's purpose of the proofs: a seal.UseMac purpose with CallerGeneration, as SealPurposes declares it.
const DefaultEntryPurpose = "ring-entry"

// EventUntrustedKey is an entry of a ring that the block does not believe (EntriesProven): it names the purpose, the kid and the state
// that the entry says, which nothing proves. It is made once in toldTTL for each of these in a process.
const EventUntrustedKey = "ring.untrusted_key"

const (
	// entryLabel is the label of the keyed hash, so that it is the hash of nothing else.
	entryLabel = "atoom-token-ring-entry-v1"
	// entryGeneration is the one generation of the data key of the proofs. The block names it, so that no rotation of the seal block moves
	// the key under the proofs that exist.
	entryGeneration = 1
	// maxProofs bounds what the block remembers of keyed hashes and of checked pairs; past it the memory is emptied and made again. It is
	// the most entries that an item of half of MaxRingItem holds, an entry being two octets or more.
	maxProofs = MaxRingItem / 4
	// proofLen is the length of a proof, an HMAC-SHA384: an entry with any other has none, and costs no call.
	proofLen = 48
	// macsTTL is how long the block remembers keyed hashes. The data key of the proofs changes when the seal block moves to proven wraps,
	// and when it is erased: a block that kept the hashes of the key before would put proofs on entries that no other instance believes.
	macsTTL = 15 * time.Minute
	// noPairTTL is the longest the block remembers that the seal block answered that a blob is not the pair: what an operator puts right
	// at the key store is seen again without a restart.
	noPairTTL = 5 * time.Minute
	// maxTold bounds the entries that were reported as untrusted; past it no more are reported until the memory is emptied, once in toldTTL.
	maxTold = 4096
	toldTTL = time.Hour
	// checkBackoffCap is the longest wait before a pair that the seal block could not check is asked about again.
	checkBackoffCap = 5 * time.Second
)

// errMac is a proof that the seal block did not make: the call fails, and no entry is called untrusted for it.
var errMac = errors.New("token: the seal block did not serve the proof of a ring entry")

// errFirstForm is a keyed hash of a seal block without proven wraps in EntriesProven (it was started again under this block): a proof of
// its data key is worth nothing.
var errFirstForm = fmt.Errorf("%w: it no longer uses proven wraps (seal.WrapsProven)", errMac)

// existingHint is what a refused proof says where the block may not have a data key made: the way out is a person's.
const existingHint = "under Entries: EntriesProven no data key is made for a ring that is in use; where the key is new or gone, " +
	"stop every instance of the ring and run it once with EntriesUnproven; a key that does not open is put right or removed at the " +
	"seal block first (docs/token-block.md, The move)"

// wrapHint is what a proof that was refused for reason wrap says where the block may have a data key made: the seal block writes over
// none that is there.
const wrapHint = "a data key of the proofs that does not open is put right or removed at the seal block; one that is not wrapped for " +
	"it yet needs a Rewrap (docs/token-block.md, The proof of an entry)"

// checkWait is a pair the seal block could not check: the error it answered and when it is asked again.
type checkWait struct {
	err   error
	next  time.Time
	delay time.Duration
}

func (b *Block) entryPurpose() string {
	if b.opts.EntryPurpose != "" {
		return b.opts.EntryPurpose
	}
	return DefaultEntryPurpose
}

// ProofScope is the scope in which a block with these options asks the seal block for the proofs of the ring of a purpose. Each ring has
// a data key of its own, so what becomes of one ring's item or key voids no proof of another ring: EntryScope and a dot when it is not
// empty, "ring-", and the first 26 characters of the lower-case base32 of the SHA-256 of the installation, after the four octets of its
// length, and the ring's key in the store. Two rings of one installation that have the same key in two stores need two EntryScopes.
func (o Options) ProofScope(purpose string) string {
	in := binary.BigEndian.AppendUint32(nil, uint32(len(o.Installation))) //nolint:gosec // an option
	d := sha256.Sum256(append(append(in, o.Installation...), o.ringKey(purpose)...))
	s := "ring-" + strings.ToLower(base32.StdEncoding.EncodeToString(d[:])[:26])
	if o.EntryScope != "" {
		return o.EntryScope + "." + s
	}
	return s
}

// checksProofs says whether this process can tell a proven entry of the purpose's ring from another: it has a seal block, and it is not a
// minter of the ring's wrapped pairs, which opens none and believes the item.
func (b *Block) checksProofs(p Purpose) bool {
	return b.opts.Seal != nil && (p.wrapped() == nil || b.opts.Role == RoleServer)
}

// proofInput is what the keyed hash of an entry is over: the installation, the ring's prefix and purpose, and the entry, each field with
// its length. A wrapped pair is proven by what never changes of it (its kid, which is the thumbprint of its public key, its algorithm,
// its source, its generation, and the interval in seconds that numbers the generations) and by whether it is revoked; every other entry
// by all of it.
func (b *Block) proofInput(p Purpose, interval int64, k *tokenv1alpha1.RingKey) []byte {
	form := "entry"
	if isWrapped(k) {
		form = "pair"
		if k.GetState() == stateRevoked {
			form = "revoked-pair"
		}
	}
	return b.proofInputAs(p, interval, k, form)
}

func (b *Block) proofInputAs(p Purpose, interval int64, k *tokenv1alpha1.RingKey, form string) []byte {
	var out []byte
	add := func(v []byte) {
		out = binary.BigEndian.AppendUint32(out, uint32(len(v))) //nolint:gosec // a field of an item of at most MaxRingItem, or an option
		out = append(out, v...)
	}
	text := func(v string) { add([]byte(v)) }
	number := func(v uint64) { add(binary.BigEndian.AppendUint64(nil, v)) }
	signed := func(v int64) { number(uint64(v)) } //nolint:gosec // the two's complement, one to one
	text(b.opts.Installation)
	add(b.ringKey(""))
	text(p.Name)
	text(form)
	text(k.GetKid())
	text(k.GetAlgorithm())
	signed(int64(k.GetSource()))
	number(k.GetGeneration())
	if form != "entry" {
		signed(interval)
		return out
	}
	text(k.GetKeyId())
	add(k.GetSpkiDer())
	text(k.GetNode())
	text(k.GetSlot())
	signed(int64(k.GetState()))
	signed(k.GetAddedUnixMs())
	signed(k.GetStateSinceUnixMs())
	signed(k.GetConfirmedUnixMs())
	signed(k.GetNotBeforeUnixMs())
	add(k.GetWrappedBlob())
	return out
}

// mac is the keyed hash of an input of the ring of p, from the memory of this process or from the seal block. With existing the seal
// block hashes only under a data key that exists and opens: it makes none and writes over none. In EntriesProven a hash counts only when
// its answer says that the seal block uses proven wraps.
func (b *Block) mac(ctx context.Context, p Purpose, input []byte, existing bool) ([]byte, error) {
	digest := sha256.Sum256(input)
	now := b.now()
	b.proofMu.Lock()
	if age.Of(now, b.macsSince) >= macsTTL {
		clear(b.macs)
		b.macsSince = now
	}
	tag := b.macs[digest]
	b.proofMu.Unlock()
	if tag != nil {
		return tag, nil
	}
	res, err := b.opts.Seal.Mac(ctx, connect.NewRequest(&sealv1alpha1.MacRequest{
		Purpose: b.entryPurpose(), Scope: b.opts.ProofScope(p.Name), Label: entryLabel, Input: input, Generation: entryGeneration,
		Existing: existing,
	}))
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil && existing:
		return nil, fmt.Errorf("%w (%s): %w", errMac, existingHint, err)
	case err != nil:
		if reason, _ := refusal.Reason(err); reason == seal.ReasonWrap {
			return nil, fmt.Errorf("%w (%s): %w", errMac, wrapHint, err)
		}
		return nil, fmt.Errorf("%w: %w", errMac, err)
	case len(res.Msg.GetMac()) != proofLen:
		return nil, errMac
	case b.opts.Entries == EntriesProven && !res.Msg.GetProvenWraps():
		return nil, errFirstForm
	}
	tag = res.Msg.GetMac()
	b.proofMu.Lock()
	if len(b.macs) >= maxProofs {
		clear(b.macs)
	}
	b.macs[digest] = tag
	b.proofMu.Unlock()
	return tag, nil
}

// kidIsKey says whether a wrapped pair's public key, when the entry holds it, is the key of its kid: the proof covers the kid, and so the
// key.
func kidIsKey(k *tokenv1alpha1.RingKey) bool {
	if len(k.GetSpkiDer()) == 0 {
		return true
	}
	pk, err := parsePublic(k.GetAlgorithm(), k.GetSpkiDer())
	return err == nil && pk.thumbprint() == k.GetKid()
}

// hasProof says whether the proof of an entry holds. A revoked pair may carry the proof of the pair as it was: a minter revokes and makes
// no proof, and a revocation only takes away.
func (b *Block) hasProof(ctx context.Context, p Purpose, interval int64, k *tokenv1alpha1.RingKey, existing bool) (bool, error) {
	if len(k.GetProof()) == 0 || (isWrapped(k) && !kidIsKey(k)) {
		return false, nil
	}
	tag, err := b.mac(ctx, p, b.proofInput(p, interval, k), existing)
	if err != nil {
		return false, err
	}
	if hmac.Equal(tag, k.GetProof()) {
		return true, nil
	}
	if !isWrapped(k) || k.GetState() != stateRevoked {
		return false, nil
	}
	if tag, err = b.mac(ctx, p, b.proofInputAs(p, interval, k, "pair"), existing); err != nil {
		return false, err
	}
	return hmac.Equal(tag, k.GetProof()), nil
}

// checkPair asks the seal block whether the blob of an entry without a proof is the pair of its kid (CheckWrapped), and remembers the
// answer. wait is why it could not be asked: the entry is then neither believed nor called untrusted, and is asked about again.
func (b *Block) checkPair(ctx context.Context, p Purpose, k *tokenv1alpha1.RingKey) (ok bool, wait error) {
	// Only a generation that the seal block takes now is asked about: from one interval before its start to the end of its window.
	w := p.Ring.Wrapped
	now := b.now()
	if k.GetGeneration() > w.generationAt(now.Add(w.interval())) || !now.Before(end(p, k).Add(b.sealOverlap[p.Name])) {
		return false, nil
	}
	if len(k.GetWrappedBlob()) == 0 || !kidIsKey(k) || len(k.GetSpkiDer()) == 0 {
		return false, nil
	}
	input := b.proofInputAs(p, seconds(w.interval()), k, "pair")
	input = append(input, k.GetWrappedBlob()...)
	digest := sha256.Sum256(input)
	b.proofMu.Lock()
	if age.Of(now, b.noPairSince) >= noPairTTL {
		maps.DeleteFunc(b.checked, func(_ [32]byte, ok bool) bool { return !ok })
		b.noPairSince = now
	}
	answer, known := b.checked[digest]
	held := b.waits[digest]
	b.proofMu.Unlock()
	if known {
		return answer, nil
	}
	if held != nil && now.Before(held.next) && held.next.Sub(now) <= checkBackoffCap {
		return false, held.err
	}
	c := b.rootContext(p, k.GetGeneration())
	_, err := b.opts.Seal.CheckWrapped(ctx, connect.NewRequest(&sealv1alpha1.CheckWrappedRequest{
		Purpose: p.Name, Scope: c.GetScope(), Domain: c.GetDomain(), Installation: c.GetInstallation(), Generation: c.GetGeneration(),
		Blob: k.GetWrappedBlob(), Kid: k.GetKid(), Algorithm: p.Algorithm,
	}))
	if err != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	b.proofMu.Lock()
	defer b.proofMu.Unlock()
	if err != nil && !notThePair(err) {
		delay := sealBackoffStart
		if held != nil {
			delay = min(held.delay*2, checkBackoffCap)
		}
		if len(b.waits) >= maxProofs {
			clear(b.waits)
		}
		b.waits[digest] = &checkWait{err: wrappedSealError(err), next: now.Add(delay), delay: delay}
		return false, b.waits[digest].err
	}
	if len(b.checked) >= maxProofs {
		clear(b.checked)
	}
	b.checked[digest] = err == nil
	delete(b.waits, digest)
	return err == nil, nil
}

// notThePair is a refusal of CheckWrapped that says the entry is not a pair of the ring, and will say so again.
func notThePair(err error) bool {
	if code := connect.CodeOf(err); code != connect.CodeInvalidArgument && code != connect.CodeFailedPrecondition {
		return false
	}
	switch reason, _ := refusal.Reason(err); reason {
	case seal.ReasonBlob, seal.ReasonKey, seal.ReasonAlgorithm, seal.ReasonContext, seal.ReasonRevoked:
		return true
	}
	return false
}

// factKid is a kid as a fact or an answer names it: a text that is not a kid is left out.
func factKid(kid string) string {
	if !validKid(kid) {
		return ""
	}
	return kid
}

// reportUntrusted makes the fact of an entry that the block does not believe, once for its purpose, kid and state in toldTTL: a dropped entry does not
// hide an active one of the same kid.
func (b *Block) reportUntrusted(ctx context.Context, op Op, p Purpose, k *tokenv1alpha1.RingKey) {
	key := toldEntry{purpose: p.Name, kid: factKid(k.GetKid()), state: stateWord(k.GetState())}
	now := b.now()
	b.proofMu.Lock()
	if age.Of(now, b.toldSince) >= toldTTL {
		clear(b.told)
		b.toldSince = now
	}
	_, done := b.told[key]
	if !done && len(b.told) < maxTold {
		b.told[key] = struct{}{}
	} else {
		done = true
	}
	b.proofMu.Unlock()
	if !done {
		b.observeEvent(ctx, Event{Action: EventUntrustedKey, Op: op, Purpose: p.Name, Kid: key.kid, State: key.state})
	}
}

// notBelieved puts an entry aside: it stays in the item and takes no part in the view.
func (b *Block) notBelieved(ctx context.Context, op Op, p Purpose, v *ringView, k *tokenv1alpha1.RingKey) {
	v.untrusted[k] = true
	b.reportUntrusted(ctx, op, p, k)
}

// supersedes says which of two believed entries of one kid is the one: a revocation, and between two of the same kind the one whose
// state is the later.
func supersedes(a, b *tokenv1alpha1.RingKey) bool {
	ar, br := a.GetState() == stateRevoked, b.GetState() == stateRevoked
	if ar != br {
		return ar
	}
	return a.GetStateSinceUnixMs() > b.GetStateSinceUnixMs()
}

// ringView is one read of a ring item as the block takes it.
type ringView struct {
	item  *tokenv1alpha1.RingState // as it was read
	state *tokenv1alpha1.RingState // the entries the block believes, in the item's order: what the rules of the ring run over
	// seen are the entries of the item that went into state, read the entries of the item, and listed those that are believed and whose
	// kid the host's Options.Revoked names.
	seen, read map[*tokenv1alpha1.RingKey]bool
	listed     []*tokenv1alpha1.RingKey
	// untrusted are the entries without a proof that are not believed; stampable the ones that may get a proof (adopted: those that get
	// their first one without a change); before the input of the proof of each proven entry, as it was read.
	untrusted, stampable, adopted map[*tokenv1alpha1.RingKey]bool
	before                        map[*tokenv1alpha1.RingKey]string
	// waiting is why a pair without a proof could not be checked (EntriesProven).
	waiting error
	// interval is what the proofs of the wrapped pairs are over (proofInput): the declaration's, never the one that only the item names.
	// A ring of slots declares none; there it is the item's, so that a pair in it is seen and the ring refused.
	interval int64
	// existing says that the proofs of this read are made only under a data key that exists: EntriesProven, unless onlyFresh.
	existing bool
	// abort says the item is not to be written: it does not match the declaration.
	abort bool
}

// viewOptions are what a view takes besides the item: the keys of this node's slots, and the kid of a Revoke, which sees the entries that
// Options.Revoked names, and every believed entry of its kid.
type viewOptions struct {
	held   []slotKey
	revoke string
}

// onlyFresh says whether an item holds nothing that another data key of the proofs would void, or that was believed before entries had
// proofs: it is empty, or it holds only what a minter leaves, pairs that have no proof yet and are not retired, dropped or revoked. Such
// a pair is proven by its blob, so a first data key loses nothing.
func onlyFresh(item *tokenv1alpha1.RingState) bool {
	return !slices.ContainsFunc(item.GetKeys(), func(k *tokenv1alpha1.RingKey) bool {
		return !isWrapped(k) || len(k.GetProof()) > 0 || (k.GetState() != statePre && k.GetState() != stateActive)
	})
}

// viewRing is the view of a ring item: it checks the proofs, asks the seal block about pairs that have none, and writes nothing.
func (b *Block) viewRing(ctx context.Context, op Op, p Purpose, item *tokenv1alpha1.RingState, o viewOptions) (*ringView, error) {
	v := &ringView{
		item: item, state: &tokenv1alpha1.RingState{WrappedIntervalSeconds: item.GetWrappedIntervalSeconds()},
		seen: map[*tokenv1alpha1.RingKey]bool{}, read: map[*tokenv1alpha1.RingKey]bool{}, untrusted: map[*tokenv1alpha1.RingKey]bool{},
		stampable: map[*tokenv1alpha1.RingKey]bool{}, adopted: map[*tokenv1alpha1.RingKey]bool{}, before: map[*tokenv1alpha1.RingKey]string{},
	}
	if v.interval = item.GetWrappedIntervalSeconds(); p.wrapped() != nil {
		v.interval = seconds(p.Ring.Wrapped.interval())
	}
	checks := b.checksProofs(p)
	proven := b.opts.Entries == EntriesProven
	if checks && proven {
		v.existing = !onlyFresh(item)
	}
	var believed []*tokenv1alpha1.RingKey
	for _, k := range item.GetKeys() {
		v.read[k] = true
		// A pair signs and verifies by its public key: without one it is no pair, unless it does neither any more.
		if isWrapped(k) && len(k.GetSpkiDer()) == 0 && k.GetState() != stateRevoked && k.GetState() != stateDropped {
			b.notBelieved(ctx, op, p, v, k)
			continue
		}
		if !checks {
			believed = append(believed, k)
			continue
		}
		ok, err := b.hasProof(ctx, p, v.interval, k, v.existing)
		if err != nil {
			return nil, err
		}
		if ok {
			v.stampable[k] = true
			v.before[k] = string(b.proofInput(p, v.interval, k))
			believed = append(believed, k)
			continue
		}
		adopted, wait := b.adoptable(ctx, p, k, o.held)
		if adopted {
			v.stampable[k], v.adopted[k] = true, true
		}
		switch {
		case adopted || !proven:
			believed = append(believed, k)
		case wait != nil:
			v.waiting = wait
		default:
			b.notBelieved(ctx, op, p, v, k)
		}
	}
	// One entry for each kid, so that a revocation of a kid holds for every entry of it. A Revoke takes every entry of its kid that is
	// believed, so that no other entry of the kid goes on.
	one := make(map[string]*tokenv1alpha1.RingKey, len(believed))
	for _, k := range believed {
		if w := one[k.GetKid()]; w == nil || supersedes(k, w) {
			one[k.GetKid()] = k
		}
	}
	for _, k := range believed {
		switch w := one[k.GetKid()]; {
		case o.revoke != "" && k.GetKid() == o.revoke:
			v.seen[k] = true
			v.state.Keys = append(v.state.Keys, k)
		case k != w && proto.Equal(k, w):
			v.untrusted[k] = true // a copy says nothing that the entry does not
		case k != w:
			b.notBelieved(ctx, op, p, v, k)
		case k.GetState() != stateRevoked && b.revoked(k.GetKid()) && o.revoke == "":
			v.listed = append(v.listed, k)
		default:
			v.seen[k] = true
			v.state.Keys = append(v.state.Keys, k)
		}
	}
	return v, nil
}

// revoked says whether the host's Options.Revoked names the kid.
func (b *Block) revoked(kid string) bool { return b.revokedKids[kid] }

// adoptable says whether an entry without a proof may get one: in EntriesProven only a wrapped pair whose blob the seal block opens; in
// EntriesUnproven also a revocation, which only takes away, and a key that a slot of this node holds now.
func (b *Block) adoptable(ctx context.Context, p Purpose, k *tokenv1alpha1.RingKey, held []slotKey) (bool, error) {
	proven := b.opts.Entries == EntriesProven
	if !proven && k.GetState() == stateRevoked {
		return true, nil
	}
	if isWrapped(k) {
		if p.wrapped() == nil || b.opts.Role != RoleServer || (k.GetState() != statePre && k.GetState() != stateActive) {
			return false, nil
		}
		return b.checkPair(ctx, p, k)
	}
	if proven || k.GetNode() != b.opts.Node {
		return false, nil
	}
	return slices.ContainsFunc(held, func(h slotKey) bool {
		return h.c.kid == k.GetKid() && h.c.keyID == k.GetKeyId() && k.GetAlgorithm() == p.Algorithm &&
			hmac.Equal(h.c.key.spki, k.GetSpkiDer())
	}), nil
}

// stamp puts the proofs of the entries that the call made, changed or adopted, and says how many. An entry that had no proof the block
// could vouch for gets none, so that no change of the ring gives an entry a proof that it did not earn.
func (b *Block) stamp(ctx context.Context, p Purpose, v *ringView) (int, error) {
	if !b.checksProofs(p) {
		return 0, nil
	}
	n := 0
	for _, k := range v.state.GetKeys() {
		if v.read[k] && !v.stampable[k] && (b.opts.Entries == EntriesProven || k.GetState() != stateRevoked) {
			continue
		}
		input := b.proofInput(p, v.interval, k)
		if prev, ok := v.before[k]; ok && prev == string(input) {
			continue
		}
		tag, err := b.mac(ctx, p, input, v.existing)
		if err != nil {
			return 0, err
		}
		k.Proof = tag
		n++
	}
	return n, nil
}

// merged is the item to write: the entries as they were read, those the block does not believe included, without the ones the rules
// forgot, and with the new ones after them.
func (v *ringView) merged() *tokenv1alpha1.RingState {
	have := make(map[*tokenv1alpha1.RingKey]bool, len(v.state.GetKeys()))
	for _, k := range v.state.GetKeys() {
		have[k] = true
	}
	out := &tokenv1alpha1.RingState{WrappedIntervalSeconds: v.state.GetWrappedIntervalSeconds()}
	for _, k := range v.item.GetKeys() {
		if !v.seen[k] || have[k] {
			out.Keys = append(out.Keys, k)
		}
	}
	for _, k := range v.state.GetKeys() {
		if !v.read[k] {
			out.Keys = append(out.Keys, k)
		}
	}
	return out
}
