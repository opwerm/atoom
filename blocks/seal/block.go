package seal

import (
	"context"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/blocks/seal/internal/envelope"
	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/key/signature"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// The reasons of the block's refusals: a closed list (docs/seal-block.md, "Refusals").
const (
	ReasonPurpose     = "purpose"     // not a purpose of the declaration, or not one of the call's use
	ReasonScope       = "scope"       // not a scope
	ReasonAddress     = "address"     // no address, more than 16 parts, or a part longer than 1024 octets
	ReasonItems       = "items"       // an Open of no item or of more than 64
	ReasonLabel       = "label"       // a Mac label that is empty, longer than 1024 octets or not UTF-8
	ReasonGeneration  = "generation"  // a generation where the purpose takes none, or none where it needs one
	ReasonSize        = "size"        // a plaintext or a content longer than 1 MiB
	ReasonOpen        = "open"        // an envelope that does not open: the one answer, whatever the cause
	ReasonRule        = "rule"        // the host's rules refused the call
	ReasonCreate      = "create"      // the key does not exist and the rules did not allow the call to make it
	ReasonWrap        = "wrap"        // the key exists and is not wrapped for this instance yet, or this instance is not a recipient
	ReasonStore       = "store"       // the store port did not answer
	ReasonKey         = "key"         // the key port did not answer
	ReasonRecipients  = "recipients"  // the host's list of recipients did not answer in time, has more than the store writes at once, or a Rewrap that removes wraps has none
	ReasonCompromised = "compromised" // the current generation is marked compromised and no newer one exists
	ReasonUnderRoot   = "under_root"  // a Rewrap of a block whose data keys lie under the root: it has no wraps (DataKeysUnderRoot)
	ReasonDenied      = "denied"      // the key store refuses the block a call to the root of the data keys: its sign-in or its policy
	ReasonRotate      = "rotate"      // a generation that the line needs is missing: a Rotate ends it, or the generation coming back
	ReasonHeld        = "held"        // the line is already above the generation that a Rotate asked for
	ReasonImporting   = "importing"   // an import of a file of wraps into the store is not finished: end it with wrapsfile.Import or Abort
)

// The limits of a call.
const (
	MaxOpenItems    = 64
	MaxAddressParts = 16
	MaxValue        = 1 << 20
	MaxLabel        = 1024
)

// Block is the seal block: a handler of SealService over the key and store ports. It is safe for concurrent use.
type Block struct {
	sealv1alpha1connect.UnimplementedSealServiceHandler

	opts      Options
	purposes  map[string]Purpose
	wrapping  *ecdh.PublicKey
	recipient string
	startID   string // names this start of the block: a caller sees by it that the revoked pairs held in memory were lost
	cache     *cache
	pairs     *pairCache

	// items is Options.Items as the block reads it (reads), and settled says (its lowest bit; the rest counts the times it was taken back) that the block found an item in it and no marker of an
	// unfinished import (gate, importing.go).
	items   storev1alpha1connect.ItemServiceClient
	settled atomic.Uint64

	flightMu    sync.Mutex
	flights     map[keyRef]*flight
	pairFlights map[flightRef]*pairFlight
	// wipeEpoch counts the Forgets, Erases of wrapped purposes, RevokeWrapped calls and Closes (under flightMu): see openPair.
	wipeEpoch atomic.Uint64
	// makes holds the makes of data keys that are under way (make), under flightMu, for staleKeys to mark as it marks the flights.
	makes map[keyRef]*atomic.Bool
	// makeLocks lets one maker at a time work on a line; a caller that waits for it leaves when its context ends.
	makeLocks lineLocks
	// bound is the most one open or one make takes (Options.OpenTimeout).
	bound time.Duration

	// sweeper wipes what has ended in the two caches; Close stops it, and so does the cleanup of a block dropped without Close.
	sweeper *sweeper

	// revoked is the set of the wrapped pairs that RevokeWrapped refused, each until the end of its generation's window (isRevoked,
	// refusePair). It is in memory only: a restart forgets it.
	revokeMu sync.Mutex
	revoked  map[revokedRef]time.Time

	// rootKeyID is the key_id that the root answered first, or the host's RootKeyID: another answer is refused. dataRootKeyID is the same
	// of the root of the data keys (DataKeysUnderRoot), which may be another key.
	rootMu        sync.Mutex
	rootKeyID     string
	dataRootKeyID string
	// afterGet is a seam of the tests, called between the cache lookup of SignWrapped and the use of the entry.
	afterGet func()
	// afterEpoch is a seam of the tests, called in SignWrapped between the read of the wipe epoch and the check of the set of the revoked:
	// the two reads whose order RevokeWrapped relies on.
	afterEpoch func()
	// betweenRevoke is a seam of the tests, called in RevokeWrapped between the two steps whose order SignWrapped relies on: the put in
	// the set of the revoked and the move of the wipe epoch.
	betweenRevoke func()

	budgetMu sync.Mutex
	budgets  map[keyRef]*budget

	untrusted untrusted
	// memory is what the process has taken of its lines and told of them (rule.go). Forget and Close leave it.
	memory *memory
}

// proven says whether the block seals under proven wraps.
func (b *Block) proven() bool { return b.opts.Wraps == WrapsProven }

// New checks the options, makes sure the wrapping key and the signing keys exist in the key store (Ensure, which never exports), and
// returns the block. It reads the key store's Capabilities first and refuses one that does not serve the block's declaration
// (KeyPurposes, or KeyPurposesUnderRoot), so a host that started its driver without it learns at the start and not at the first seal.
// With DataKeysUnderRoot there is no wrapping key, and the root is first used by the first call that needs a data key.
func New(ctx context.Context, opts Options) (*Block, error) {
	opts, byName, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	caps, err := opts.Keys.Capabilities(ctx, connect.NewRequest(&keyv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return nil, fmt.Errorf("seal: the key port's Capabilities: %w", err)
	}
	served := map[string]*keyv1alpha1.PurposeInfo{}
	for _, p := range caps.Msg.GetPurposes() {
		served[p.GetName()] = p
	}
	decls, helper := KeyPurposesRoot(opts.WrappingPurpose, opts.RootPurpose, opts.Purposes), "seal.KeyPurposes"
	if opts.DataKeys == DataKeysUnderRoot {
		decls, helper = KeyPurposesUnderRoot(opts.DataRootPurpose, opts.RootPurpose, opts.Purposes), "seal.KeyPurposesUnderRoot"
	}
	for _, d := range decls {
		p := served[d.Name]
		for _, op := range d.Operations {
			if p == nil || p.GetAlgorithm() != d.Algorithm || !slices.Contains(p.GetOperations(), string(op)) {
				return nil, fmt.Errorf("seal: the key store does not serve the purpose %q as %s with %s: start it with %s", d.Name, d.Algorithm, op, helper)
			}
		}
		if d.Algorithm == purpose.ROOT && slices.Contains(p.GetOperations(), string(purpose.Encrypt)) {
			// The block is the server of records 0049 and 0099: it opens blobs and at most makes data keys, so a root that it could encrypt
			// under is a configuration that lets a leaked block make signing pairs.
			return nil, fmt.Errorf("seal: the key store lets this block encrypt under the root %q: declare it without encrypt for the seal block (record 0049: the server never encrypts)", d.Name)
		}
	}
	var wrapping *ecdh.PublicKey
	var label string
	if opts.DataKeys != DataKeysUnderRoot {
		res, err := opts.Keys.Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: opts.WrappingPurpose, Algorithm: purpose.ECDHP384}))
		if err != nil {
			return nil, fmt.Errorf("seal: the wrapping key: %w", err)
		}
		if wrapping, err = parseP384(res.Msg.GetSpkiDer()); err != nil {
			return nil, err
		}
		label = recipientLabel(wrapping)
	}
	for _, p := range opts.Purposes {
		if p.Use != UseSign {
			continue
		}
		if _, err := opts.Keys.Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: p.Name, Algorithm: p.Algorithm})); err != nil {
			return nil, fmt.Errorf("seal: the key of the purpose %q: %w", p.Name, err)
		}
	}
	b := &Block{
		opts: opts, purposes: byName, wrapping: wrapping, recipient: label, startID: rand.Text(), dataRootKeyID: opts.DataRootKeyID,
		bound: opts.OpenTimeout, memory: newMemory(),
		cache: newCache(opts.CacheTTL, opts.Now), flights: map[keyRef]*flight{}, budgets: map[keyRef]*budget{},
		pairs: newPairCache(opts.WrappedKeyTTL, opts.Now), pairFlights: map[flightRef]*pairFlight{},
		rootKeyID: opts.RootKeyID, revoked: map[revokedRef]time.Time{},
		makes:     map[keyRef]*atomic.Bool{},
		untrusted: untrusted{told: map[keyRef]time.Time{}, warned: map[warning]time.Time{}, closed: map[found]time.Time{}},
	}
	b.items = keyReads{opts.Items, b} // New makes no store call: the first call that needs a key looks (gate)
	b.sweeper = startSweeper(b.cache, b.pairs)
	// A block that its host drops without Close is still collected: the sweeper holds the two caches and not the block, and the
	// cleanup stops it.
	runtime.AddCleanup(b, func(s *sweeper) { s.signal() }, b.sweeper)
	return b, nil
}

// sweepEvery is how often the sweeper wipes the entries of the two caches whose time has ended.
const sweepEvery = time.Minute

// sweeper wipes, each minute, every opened data key and every opened pair whose time has ended, by the block's clock (Options.Now). A
// lookup wipes an entry that has ended too, but an entry that no call looks up again (a key of a scope that is no longer used, a pair
// whose generation's window has ended) would otherwise stay in memory until Forget or Close. It runs from New until Close, or until the
// block is collected. It holds the two caches and its channels, never the block.
type sweeper struct {
	cache *cache
	pairs *pairCache
	once  sync.Once
	stop  chan struct{}
	kick  chan chan struct{} // runs one pass now and closes the channel it is given: a seam of the tests
	done  chan struct{}      // closed when the goroutine has ended
}

func startSweeper(c *cache, p *pairCache) *sweeper {
	s := &sweeper{cache: c, pairs: p, stop: make(chan struct{}), kick: make(chan chan struct{}), done: make(chan struct{})}
	go s.run()
	return s
}

func (s *sweeper) run() {
	defer close(s.done)
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.sweep()
		case done := <-s.kick:
			s.sweep()
			close(done)
		}
	}
}

func (s *sweeper) sweep() {
	s.cache.sweep()
	s.pairs.sweep()
}

// signal tells the goroutine to end, once, and does not wait.
func (s *sweeper) signal() { s.once.Do(func() { close(s.stop) }) }

// halt ends the goroutine and waits for it.
func (s *sweeper) halt() {
	s.signal()
	<-s.done
}

// Handler returns the path and the handler of SealService, to mount on a socket's mux or on an in-memory transport.
func (b *Block) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return sealv1alpha1connect.NewSealServiceHandler(b, codec.CoreHandlerOptions(opts...)...)
}

// Recipient is this instance's recipient label: the lower-case base32 of the RFC 7638 thumbprint of its wrapping key. It is empty with
// DataKeysUnderRoot, which has no wrapping key.
func (b *Block) Recipient() string { return b.recipient }

// WrappingKey is this instance's wrapping public key, for a host that lists the recipients of its installation. It is nil with
// DataKeysUnderRoot.
func (b *Block) WrappingKey() *ecdh.PublicKey { return b.wrapping }

// Forget drops every cached data key and wipes it, and forgets the current generations: the next call opens its key again from its wrap.
// A host calls it when it learns that keys were erased elsewhere and will not wait for its next Rewrap.
// It also wipes every opened signing pair of SignWrapped. It does not forget the pairs that RevokeWrapped refused: a refusal ends only at
// the end of its generation's window.
func (b *Block) Forget() {
	// Before the drops, so that an open under way cannot put its key or its pair after them.
	b.staleFlights(func(flightRef) bool { return true })
	b.staleKeys(func(keyRef) bool { return true })
	b.cache.forget()
	b.pairs.forget()
	b.forgetClosed()
}

// Close wipes every cached data key and keeps none after it: the end of the host. A call after Close still works, opening its key from
// its wrap each time (and a SignWrapped, opening its pair through the root each time). It stops the sweeper, and may be called again.
func (b *Block) Close() {
	b.sweeper.halt()
	b.staleFlights(func(flightRef) bool { return true })
	b.staleKeys(func(keyRef) bool { return true })
	b.cache.close()
	b.pairs.close()
	b.forgetClosed()
}

func (b *Block) observe(ctx context.Context, e Event) {
	if b.opts.Observe != nil {
		b.opts.Observe(ctx, e)
	}
}

// refuse reports a refusal to the host and returns it: a Connect error with the Refusal detail, its reason and field, never a value.
func (b *Block) refuse(ctx context.Context, op Op, p string, code connect.Code, reason, field string) *connect.Error {
	b.observe(ctx, Event{Action: EventRefuse, Op: op, Purpose: p, Reason: reason})
	return refusal.New(code, reason, field)
}

// decide asks the host's rules. An error of the rules that is a Connect error goes to the caller as it is; any other is rule.
func (b *Block) decide(ctx context.Context, r Request, field string) (Decision, error) {
	d, err := b.opts.Rules.Decide(ctx, r)
	if err == nil {
		return d, nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		b.observe(ctx, Event{Action: EventRefuse, Op: r.Op, Purpose: r.Purpose, Reason: ReasonRule})
		return Decision{}, ce
	}
	return Decision{}, b.refuse(ctx, r.Op, r.Purpose, connect.CodePermissionDenied, ReasonRule, field)
}

// failure turns the error of a key lookup into the refusal of a call. forOpen: a key that is not there means the value cannot open,
// which is the one answer for every cause.
func (b *Block) failure(ctx context.Context, op Op, p string, err error, forOpen bool) error {
	var ce *connect.Error
	switch {
	case errors.As(err, &ce):
		return ce
	case errors.Is(err, errImporting):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonImporting, "")
	case errors.Is(err, errBatch):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonRecipients, "")
	case errors.Is(err, envelope.ErrOpen), forOpen && errors.Is(err, errNoKey):
		return b.refuse(ctx, op, p, connect.CodePermissionDenied, ReasonOpen, "")
	case errors.Is(err, errNoKey):
		return b.refuse(ctx, op, p, connect.CodePermissionDenied, ReasonCreate, "")
	case errors.Is(err, errRootBlob), errors.Is(err, errRootUnproven), errors.Is(err, errWaits) && b.underRoot():
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonBlob, "")
	case errors.Is(err, errWaits):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonWrap, "")
	case errors.Is(err, errRotate):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonRotate, "")
	case errors.Is(err, errHeld):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonHeld, "")
	case errors.Is(err, errNotNext), errors.Is(err, errNothing), errors.Is(err, errFull):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonGeneration, "")
	case errors.Is(err, errRootDenied):
		// Unavailable, not permission_denied: a sign-in that was withdrawn is renewed at a later call, and a caller that waits asks again.
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonDenied, "")
	case errors.Is(err, errListTimeout):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonRecipients, "")
	case errors.Is(err, errRoot):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonRoot, "")
	case errors.Is(err, errRootKey):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonRoot, "")
	case errors.Is(err, errNoList):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonRecipients, "")
	case errors.Is(err, errNotWrapped), errors.Is(err, errNoSelf), errors.Is(err, errUntrusted), errors.Is(err, errUnopened):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonWrap, "")
	case errors.Is(err, errCompromised):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonCompromised, "")
	case errors.Is(err, errExhausted):
		return b.refuse(ctx, op, p, connect.CodeFailedPrecondition, ReasonGeneration, "")
	case errors.Is(err, errKeyStale):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonStale, "")
	case errors.Is(err, errStore):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonStore, "")
	case errors.Is(err, errKeyPort):
		return b.refuse(ctx, op, p, connect.CodeUnavailable, ReasonKey, "")
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("canceled"))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("deadline exceeded"))
	}
	return b.refuse(ctx, op, p, connect.CodeInternal, ReasonWrap, "")
}

// purposeOf returns the declared purpose of a call when it has one of the uses.
func (b *Block) purposeOf(name string, uses ...Use) (Purpose, bool) {
	p, ok := b.purposes[name]
	return p, ok && slices.Contains(uses, p.Use)
}

func validAddress(a []string) bool {
	if len(a) == 0 || len(a) > MaxAddressParts {
		return false
	}
	for _, p := range a {
		if len(p) > envelope.MaxPart {
			return false
		}
	}
	return true
}

// Capabilities says what the block serves.
func (b *Block) Capabilities(context.Context, *connect.Request[sealv1alpha1.CapabilitiesRequest]) (*connect.Response[sealv1alpha1.CapabilitiesResponse], error) {
	out := &sealv1alpha1.CapabilitiesResponse{Recipient: b.recipient, SealsPerGeneration: b.opts.SealsPerGeneration, SealReservation: b.opts.SealReservation, StartId: b.startID, ProvenWraps: b.proven() || b.underRoot()}
	for _, p := range b.opts.Purposes {
		info := &sealv1alpha1.PurposeInfo{Name: p.Name, Algorithm: p.Algorithm, CallerGeneration: p.CallerGeneration, Code: uint32(p.Code)}
		switch p.Use {
		case UseSeal:
			info.Use = sealv1alpha1.Use_USE_SEAL
		case UseMac:
			info.Use = sealv1alpha1.Use_USE_MAC
		case UseSign:
			info.Use = sealv1alpha1.Use_USE_SIGN
			info.Class = p.Class
		case UseSignWrapped:
			info.Use = sealv1alpha1.Use_USE_SIGN_WRAPPED
			info.Class = p.Class
			info.IntervalSeconds = uint32(p.Interval / time.Second) //nolint:gosec // whole seconds, checked at New to be a few at most
			info.OverlapSeconds = uint32(p.Overlap / time.Second)   //nolint:gosec // as above
		}
		out.Purposes = append(out.Purposes, info)
	}
	return connect.NewResponse(out), nil
}

// Seal seals a value under the current data key of its purpose and scope, bound to its address. A key that does not exist is made when
// the rules allow it.
func (b *Block) Seal(ctx context.Context, req *connect.Request[sealv1alpha1.SealRequest]) (*connect.Response[sealv1alpha1.SealResponse], error) {
	m := req.Msg
	p, ok := b.purposeOf(m.GetPurpose(), UseSeal)
	if !ok {
		return nil, b.refuse(ctx, OpSeal, m.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "purpose")
	}
	switch {
	case !validScope(m.GetScope()):
		return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodeInvalidArgument, ReasonScope, "scope")
	case !validAddress(m.GetAddress()):
		return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodeInvalidArgument, ReasonAddress, "address")
	case len(m.GetPlaintext()) > MaxValue:
		return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodeInvalidArgument, ReasonSize, "plaintext")
	}
	d, err := b.decide(ctx, Request{Op: OpSeal, Purpose: p.Name, Scope: m.GetScope(), Address: m.GetAddress(), Authorization: m.GetAuthorization()}, "purpose")
	if err != nil {
		return nil, err
	}
	l := line{scope: m.GetScope(), purpose: p.Name, proven: b.proven()}
	if ctx, err = b.gate(ctx); err != nil {
		return nil, b.failure(ctx, OpSeal, p.Name, err, false)
	}
	ctx = withAsks(ctx)
	var refused uint32 // the generation whose wrap did not prove its maker at the look before
	var last error     // of the key at the round before
	reread := false    // under the root: the line was read once more for a data key that did not open
	for looks := 0; looks < 4; looks++ {
		g, err := b.current(ctx, l)
		if err != nil {
			return nil, b.failure(ctx, OpSeal, p.Name, err, false)
		}
		if g == 0 {
			if !d.MayCreate {
				return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodePermissionDenied, ReasonCreate, "")
			}
			if g, err = b.firstKey(ctx, l, true); err != nil {
				return nil, b.failure(ctx, OpSeal, p.Name, err, false)
			}
		}
		ref := l.at(g)
		var env []byte
		// The number was read from the store, so no key is made at it here: a first key and a rotation make keys.
		last = b.withKeyMarked(ctx, ref, false, func(key []byte, compromised bool) error {
			if compromised {
				return errCompromised
			}
			// One seal of the generation's budget, after the mark and before the nonce is drawn.
			if err := b.take(ctx, ref); err != nil {
				return err
			}
			var e error
			env, e = envelope.Seal(key, b.opts.SealDomain, p.Code, g, m.GetAddress(), m.GetPlaintext())
			return e
		})
		if errors.Is(last, errUntrusted) || errors.Is(last, errRootBlob) || errors.Is(last, errUnopened) {
			asksOf(ctx).spend(b.asksFor(l))
		}
		switch err := last; {
		case errors.Is(err, errNoKey):
			// The generation that was read has no wrap now: read the line again.
			b.cache.forgetGeneration(l)
			continue
		case errors.Is(err, errLimit):
			// The generation has made its seals: move to the next, which another instance may have made already.
			if _, err := b.rotateFrom(ctx, l, g, "limit"); err != nil {
				return nil, b.failure(ctx, OpSeal, p.Name, err, false)
			}
			continue
		case (errors.Is(err, errUntrusted) || errors.Is(err, errUnopened)) && g != refused:
			// The wrap does not open, and the current generation may have been read before it changed: look once more. The same
			// generation again is the answer.
			refused = g
			b.cache.forgetGeneration(l)
			continue
		case errors.Is(err, errRootBlob) && !reread:
			// The cached current generation no longer opens: read the line once more, where another instance may have rotated past it.
			reread = true
			looks-- // it is not one of the looks for a key that is there
			b.cache.forgetGeneration(l)
			continue
		case errors.Is(err, errCompromised):
			// A newer generation exists when the mark was made through MarkCompromised; without one, the seal is refused.
			if cur, err := b.listed(ctx, l); err == nil && cur > g {
				continue
			}
			return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodeFailedPrecondition, ReasonCompromised, "")
		case err != nil:
			return nil, b.failure(ctx, OpSeal, p.Name, err, false)
		}
		return connect.NewResponse(&sealv1alpha1.SealResponse{Envelope: env}), nil
	}
	if errors.Is(last, errNoKey) {
		if d.MayCreate {
			// The line changed at every look: the call may be made again.
			return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodeUnavailable, ReasonStale, "")
		}
		return nil, b.failure(ctx, OpSeal, p.Name, last, false) // the refusal of a key that is not there
	}
	return nil, b.refuse(ctx, OpSeal, p.Name, connect.CodeUnavailable, ReasonWrap, "")
}

// opening is one item of an Open that passed its checks.
type opening struct {
	ref     keyRef
	address []string
	env     []byte
}

// Open opens a batch of envelopes, all or none, with the checks of Seal for each item. The generation comes from the envelope, so an
// older generation still opens. An open never makes a key. Every failure to open is the one refusal permission_denied/open: it says
// nothing of which part failed.
func (b *Block) Open(ctx context.Context, req *connect.Request[sealv1alpha1.OpenRequest]) (*connect.Response[sealv1alpha1.OpenResponse], error) {
	m := req.Msg
	if n := len(m.GetItems()); n == 0 || n > MaxOpenItems {
		return nil, b.refuse(ctx, OpOpen, "", connect.CodeInvalidArgument, ReasonItems, "items")
	}
	jobs := make([]opening, 0, len(m.GetItems()))
	for _, it := range m.GetItems() {
		p, ok := b.purposeOf(it.GetPurpose(), UseSeal)
		switch {
		case !ok:
			return nil, b.refuse(ctx, OpOpen, it.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "items.purpose")
		case !validScope(it.GetScope()):
			return nil, b.refuse(ctx, OpOpen, p.Name, connect.CodeInvalidArgument, ReasonScope, "items.scope")
		case !validAddress(it.GetAddress()):
			return nil, b.refuse(ctx, OpOpen, p.Name, connect.CodeInvalidArgument, ReasonAddress, "items.address")
		}
		if _, err := b.decide(ctx, Request{Op: OpOpen, Purpose: p.Name, Scope: it.GetScope(), Address: it.GetAddress(), Authorization: m.GetAuthorization()}, "items.purpose"); err != nil {
			return nil, err
		}
		h, err := envelope.ParseHeader(it.GetEnvelope())
		if err != nil || h.Code != p.Code || h.Generation == 0 {
			return nil, b.refuse(ctx, OpOpen, p.Name, connect.CodePermissionDenied, ReasonOpen, "")
		}
		jobs = append(jobs, opening{ref: keyRef{scope: it.GetScope(), purpose: p.Name, generation: h.Generation}, address: it.GetAddress(), env: it.GetEnvelope()})
	}
	ctx, err := b.gate(ctx)
	if err != nil {
		return nil, b.failure(ctx, OpOpen, jobs[0].ref.purpose, err, true)
	}
	plaintexts := make([][]byte, 0, len(jobs))
	for _, j := range jobs {
		pt, err := b.openValue(ctx, j)
		if err != nil {
			for _, p := range plaintexts {
				clear(p)
			}
			return nil, b.failure(ctx, OpOpen, j.ref.purpose, err, true)
		}
		plaintexts = append(plaintexts, pt)
	}
	return connect.NewResponse(&sealv1alpha1.OpenResponse{Plaintexts: plaintexts}), nil
}

// openForms are the forms whose keys an Open tries, the form of the block's mode first: in WrapsFirstForm also the proven one, and in
// WrapsProven the first one until Options.OpenFirstFormUntil.
func (b *Block) openForms() []bool {
	switch {
	case b.underRoot():
		return []bool{false} // one kind of key, and nothing of the wrapped ones is read
	case !b.proven():
		return []bool{false, true}
	case b.opts.Now().Before(b.opts.OpenFirstFormUntil):
		return []bool{true, false}
	}
	return []bool{true}
}

// openValue opens one envelope. The two forms number their generations apart, so the generation of a header can name a key of each: they
// are tried in turn, and the cipher decides. A port that fails ends the open; anything else lets the other form be tried, and the answer is
// then of the first form tried that had a key at all.
func (b *Block) openValue(ctx context.Context, j opening) ([]byte, error) {
	var first error
	for _, proven := range b.openForms() {
		ref := j.ref
		ref.proven = proven
		var pt []byte
		err := b.withKey(ctx, ref, false, func(key []byte) error {
			var e error
			pt, e = envelope.Open(key, b.opts.SealDomain, j.env, j.address)
			return e
		})
		if err == nil {
			return pt, nil
		}
		if errors.Is(err, errStore) || errors.Is(err, errKeyPort) || errors.Is(err, errKeyStale) || ctx.Err() != nil {
			return nil, err
		}
		if first == nil || errors.Is(first, errNoKey) {
			first = err
		}
	}
	return nil, first
}

// macTag is HMAC-SHA384 under the data key over the label's length as 16 bits big-endian, the label and the input (sluis key@'s
// construction, unchanged).
func macTag(key []byte, label string, input []byte) []byte {
	h := hmac.New(sha512.New384, key)
	h.Write(binary.BigEndian.AppendUint16(nil, uint16(len(label)))) //nolint:gosec // bounded by MaxLabel
	h.Write([]byte(label))
	h.Write(input)
	return h.Sum(nil)
}

// Mac makes a keyed hash under the data key of its purpose and scope. The label is bound into the input, so two uses never produce the
// same hash for the same input. The generation is the current one, or the caller's for a purpose declared with CallerGeneration.
func (b *Block) Mac(ctx context.Context, req *connect.Request[sealv1alpha1.MacRequest]) (*connect.Response[sealv1alpha1.MacResponse], error) {
	m := req.Msg
	p, ok := b.purposeOf(m.GetPurpose(), UseMac)
	if !ok {
		return nil, b.refuse(ctx, OpMac, m.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "purpose")
	}
	label := m.GetLabel()
	switch {
	case !validScope(m.GetScope()):
		return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeInvalidArgument, ReasonScope, "scope")
	case label == "" || len(label) > MaxLabel || !utf8.ValidString(label):
		return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeInvalidArgument, ReasonLabel, "label")
	case p.CallerGeneration != (m.GetGeneration() != 0):
		return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeInvalidArgument, ReasonGeneration, "generation")
	case len(m.GetInput()) > MaxValue:
		return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeInvalidArgument, ReasonSize, "input")
	}
	d, err := b.decide(ctx, Request{Op: OpMac, Purpose: p.Name, Scope: m.GetScope(), Label: label, Generation: m.GetGeneration(), Authorization: m.GetAuthorization()}, "purpose")
	if err != nil {
		return nil, err
	}
	l := line{scope: m.GetScope(), purpose: p.Name, proven: b.proven()}
	// With existing, the call makes no key and writes over none, whatever the rules allow.
	create := d.MayCreate && !m.GetExisting()
	if ctx, err = b.gate(ctx); err != nil {
		return nil, b.failure(ctx, OpMac, p.Name, err, false)
	}
	var tag []byte
	ctx = withAsks(ctx)
	var refused uint32 // as in Seal
	reread := false    // as in Seal
	for looks := 0; looks < 3; looks++ {
		g := m.GetGeneration()
		if !p.CallerGeneration {
			if g, err = b.current(ctx, l); err != nil {
				return nil, b.failure(ctx, OpMac, p.Name, err, false)
			}
			if g == 0 {
				if m.GetExisting() {
					return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeFailedPrecondition, ReasonCreate, "")
				}
				if !d.MayCreate {
					return nil, b.refuse(ctx, OpMac, p.Name, connect.CodePermissionDenied, ReasonCreate, "")
				}
				if g, err = b.firstKey(ctx, l, true); err != nil {
					return nil, b.failure(ctx, OpMac, p.Name, err, false)
				}
			}
		}
		ref := l.at(g)
		// As in Seal, a key is made here only at a number that the caller names.
		err = b.withKey(ctx, ref, create && p.CallerGeneration, func(key []byte) error {
			tag = macTag(key, label, m.GetInput())
			return nil
		})
		if errors.Is(err, errUntrusted) || errors.Is(err, errRootBlob) || errors.Is(err, errUnopened) {
			asksOf(ctx).spend(b.asksFor(l))
		}
		if errors.Is(err, errRootBlob) && !reread && !p.CallerGeneration {
			reread = true
			looks--
			b.cache.forgetGeneration(l)
			continue
		}
		if errors.Is(err, errNoKey) && !p.CallerGeneration {
			b.cache.forgetGeneration(l)
			continue
		}
		if errors.Is(err, errUnopened) && !p.CallerGeneration && g != refused {
			refused = g // as for errUntrusted below
			b.cache.forgetGeneration(l)
			continue
		}
		if errors.Is(err, errUntrusted) {
			if !p.CallerGeneration {
				if g == refused {
					break
				}
				refused = g
				b.cache.forgetGeneration(l)
				continue
			}
			// The caller names the generation, so there is no other to move to. The item is written over only for a purpose that says so:
			// a wrong setting of this block also makes a good wrap untrusted, and what is written over does not come back.
			if create && p.ReplaceUntrusted {
				if err = b.replaceUntrusted(ctx, ref); err == nil {
					err = errUntrusted // should the loop end here: the replaced key was not read
					continue
				}
			}
		}
		break
	}
	if m.GetExisting() && errors.Is(err, errNoKey) {
		return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeFailedPrecondition, ReasonCreate, "")
	}
	if errors.Is(err, errNoKey) && d.MayCreate && !p.CallerGeneration {
		// As in Seal: the line changed at every look, and the call may be made again.
		return nil, b.refuse(ctx, OpMac, p.Name, connect.CodeUnavailable, ReasonStale, "")
	}
	if err != nil {
		return nil, b.failure(ctx, OpMac, p.Name, err, false)
	}
	return connect.NewResponse(&sealv1alpha1.MacResponse{Mac: tag, ProvenWraps: b.proven() || b.underRoot()}), nil
}

// digest hashes content for the algorithm of a signing purpose: SHA-384 for ES384, SHA-256 for ES256 and RS256.
func digest(algorithm string, content []byte) []byte {
	if algorithm == purpose.ES384 {
		d := sha512.Sum384(content)
		return d[:]
	}
	d := sha256.Sum256(content)
	return d[:]
}

// Sign signs content in place by the key of a signing purpose, after the host's rules, which may check what is signed. The block hashes
// the content for the algorithm and the key port signs the digest (record 0016); the response carries the DER and, for ECDSA, the raw
// r||s of a JWS.
func (b *Block) Sign(ctx context.Context, req *connect.Request[sealv1alpha1.SignRequest]) (*connect.Response[sealv1alpha1.SignResponse], error) {
	m := req.Msg
	p, ok := b.purposeOf(m.GetPurpose(), UseSign)
	if !ok {
		return nil, b.refuse(ctx, OpSign, m.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "purpose")
	}
	if len(m.GetContent()) > MaxValue {
		return nil, b.refuse(ctx, OpSign, p.Name, connect.CodeInvalidArgument, ReasonSize, "content")
	}
	if _, err := b.decide(ctx, Request{Op: OpSign, Purpose: p.Name, Content: m.GetContent(), Authorization: m.GetAuthorization()}, "purpose"); err != nil {
		return nil, err
	}
	res, err := b.opts.Keys.Sign(ctx, connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: p.Name, Digest: digest(p.Algorithm, m.GetContent()), Algorithm: p.Algorithm}))
	if err != nil {
		return nil, b.refuse(ctx, OpSign, p.Name, connect.CodeUnavailable, ReasonKey, "")
	}
	der := res.Msg.GetSignatureDer()
	raw := der
	if p.Algorithm != purpose.RS256 {
		if raw, err = signature.DERToRaw(p.Algorithm, der); err != nil {
			return nil, b.refuse(ctx, OpSign, p.Name, connect.CodeInternal, ReasonKey, "")
		}
	}
	return connect.NewResponse(&sealv1alpha1.SignResponse{SignatureDer: der, SignatureRaw: raw, KeyId: res.Msg.GetKeyId(), Algorithm: p.Algorithm}), nil
}

// PublicKey gives the public key of a signing purpose.
func (b *Block) PublicKey(ctx context.Context, req *connect.Request[sealv1alpha1.PublicKeyRequest]) (*connect.Response[sealv1alpha1.PublicKeyResponse], error) {
	p, ok := b.purposeOf(req.Msg.GetPurpose(), UseSign)
	if !ok {
		return nil, b.refuse(ctx, OpPublicKey, req.Msg.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "purpose")
	}
	if _, err := b.decide(ctx, Request{Op: OpPublicKey, Purpose: p.Name}, "purpose"); err != nil {
		return nil, err
	}
	res, err := b.opts.Keys.PublicKey(ctx, connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: p.Name}))
	if err != nil {
		return nil, b.refuse(ctx, OpPublicKey, p.Name, connect.CodeUnavailable, ReasonKey, "")
	}
	return connect.NewResponse(&sealv1alpha1.PublicKeyResponse{SpkiDer: res.Msg.GetSpkiDer(), KeyId: res.Msg.GetKeyId(), Algorithm: p.Algorithm}), nil
}

// Rotate makes a new generation of the data key of a purpose and scope: look at finished in the answer, because a call that succeeds
// may have to be followed by another (docs/seal-block.md, "Which generation is the current one"). New seals use the new generation;
// envelopes of the older ones keep opening, because their generation is in their header. With a generation in the request, that is the
// number asked for: nothing is made when it is the current one already, and the call is refused when the line is above it or the next
// number is another. A Mac purpose whose caller names the generation has no rotation here.
func (b *Block) Rotate(ctx context.Context, req *connect.Request[sealv1alpha1.RotateRequest]) (*connect.Response[sealv1alpha1.RotateResponse], error) {
	m := req.Msg
	p, ok := b.purposeOf(m.GetPurpose(), UseSeal, UseMac)
	if !ok || p.CallerGeneration {
		return nil, b.refuse(ctx, OpRotate, m.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "purpose")
	}
	if !validScope(m.GetScope()) {
		return nil, b.refuse(ctx, OpRotate, p.Name, connect.CodeInvalidArgument, ReasonScope, "scope")
	}
	if _, err := b.decide(ctx, Request{Op: OpRotate, Purpose: p.Name, Scope: m.GetScope(), Authorization: m.GetAuthorization()}, "purpose"); err != nil {
		return nil, err
	}
	ctx, err := b.gate(ctx)
	if err != nil {
		return nil, b.failure(ctx, OpRotate, p.Name, err, false)
	}
	r, err := b.rotate(ctx, line{scope: m.GetScope(), purpose: p.Name, proven: b.proven()}, m.GetGeneration())
	if err != nil {
		return nil, b.failure(ctx, OpRotate, p.Name, err, false)
	}
	return connect.NewResponse(&sealv1alpha1.RotateResponse{Generation: r.generation, Finished: r.finished(), Above: r.above, FarAbove: r.far}), nil
}

// Erase deletes every wrap of a scope, for the purposes named or for every data-key purpose: every generation and every recipient, and
// every data key under the root (record 0099), whichever the block keeps; the answer's count is of both. It
// lists and deletes until a listing finds no wrap, so a wrap that a Rewrap elsewhere wrote between a listing and its delete goes too. What
// was sealed under them does not open while they are gone. A later Seal that may make a key makes a new one, which opens nothing
// sealed under the erased one. Another instance stops opening at its next Rewrap, or when its cache entry ends.
// The opened signing pairs of the scope and of the wrapped purposes named (SignWrapped; every wrapped purpose when none is named) are
// dropped from this instance's memory too, and the rules decide on each of those purposes like on the others; their blobs are the host's
// to delete.
func (b *Block) Erase(ctx context.Context, req *connect.Request[sealv1alpha1.EraseRequest]) (*connect.Response[sealv1alpha1.EraseResponse], error) {
	m := req.Msg
	names := m.GetPurposes()
	if len(names) == 0 {
		for _, p := range b.opts.Purposes {
			if p.dataKey() || p.Use == UseSignWrapped {
				names = append(names, p.Name)
			}
		}
	}
	for _, n := range names {
		if _, ok := b.purposeOf(n, UseSeal, UseMac, UseSignWrapped); !ok {
			return nil, b.refuse(ctx, OpErase, n, connect.CodeInvalidArgument, ReasonPurpose, "purposes")
		}
	}
	// Each purpose is checked by the scope rule of its own kind: a data-key purpose by the data-key pattern, a wrapped purpose by the key
	// port's context rule (purpose.ValidateContext). A scope that one named purpose cannot take refuses the whole call, so with no
	// purposes named (every purpose of the declaration) the scope must suit every kind that the declaration has, and nothing is
	// erased on a scope that only some of the purposes could name.
	for _, n := range names {
		scoped := validScope(m.GetScope())
		if _, ok := b.purposeOf(n, UseSignWrapped); ok {
			scoped = validWrappedScope(m.GetScope())
		}
		if !scoped {
			return nil, b.refuse(ctx, OpErase, n, connect.CodeInvalidArgument, ReasonScope, "scope")
		}
	}
	if len(names) == 0 && !validScope(m.GetScope()) {
		return nil, b.refuse(ctx, OpErase, "", connect.CodeInvalidArgument, ReasonScope, "scope")
	}
	// The rules decide on every purpose that the call drops, the wrapped ones included, and one refusal refuses the whole call: nothing is
	// erased and no opened pair is dropped.
	for _, n := range names {
		if _, err := b.decide(ctx, Request{Op: OpErase, Purpose: n, Scope: m.GetScope(), Authorization: m.GetAuthorization()}, "purposes"); err != nil {
			return nil, err
		}
	}
	// The scope's wrapped signing pairs are blobs that the host keeps, not wraps of the block: the block forgets the pairs it holds open
	// for the scope and the purposes named, and the host deletes the blobs. An open that is under way for them is not kept.
	var wrapped []string
	for _, n := range names {
		if _, ok := b.purposeOf(n, UseSignWrapped); ok {
			wrapped = append(wrapped, n)
		}
	}
	b.dropPairs(m.GetScope(), wrapped)
	if slices.ContainsFunc(names, func(n string) bool { _, ok := b.purposeOf(n, UseSeal, UseMac); return ok }) {
		var err error
		if ctx, err = b.gate(ctx); err != nil {
			return nil, b.failure(ctx, OpErase, "", err, false)
		}
	}
	total := 0
	for _, n := range names {
		if _, ok := b.purposeOf(n, UseSeal, UseMac); !ok {
			continue
		}
		c, err := b.erase(ctx, m.GetScope(), n)
		total += c
		if err != nil {
			return nil, b.failure(ctx, OpErase, n, err, false)
		}
	}
	return connect.NewResponse(&sealv1alpha1.EraseResponse{Wraps: uint32(min(total, 1<<31))}), nil
}

// MarkCompromised marks a generation of a seal key compromised (sluis record 0041): the block seals under it no more, and when it was the
// current generation a new one is made, so seals go on under that. What the generation sealed still opens, until the host re-seals it
// and erases the scope, or keeps it for its retention. The mark is durable and never taken back. This instance sees it at once; another
// sees it when its cache entry of the key ends, at its next Rewrap, or at Forget: within CacheTTL at the latest.
func (b *Block) MarkCompromised(ctx context.Context, req *connect.Request[sealv1alpha1.MarkCompromisedRequest]) (*connect.Response[sealv1alpha1.MarkCompromisedResponse], error) {
	m := req.Msg
	p, ok := b.purposeOf(m.GetPurpose(), UseSeal)
	switch {
	case !ok:
		return nil, b.refuse(ctx, OpMark, m.GetPurpose(), connect.CodeInvalidArgument, ReasonPurpose, "purpose")
	case !validScope(m.GetScope()):
		return nil, b.refuse(ctx, OpMark, p.Name, connect.CodeInvalidArgument, ReasonScope, "scope")
	case m.GetGeneration() == 0:
		return nil, b.refuse(ctx, OpMark, p.Name, connect.CodeInvalidArgument, ReasonGeneration, "generation")
	}
	if _, err := b.decide(ctx, Request{Op: OpMark, Purpose: p.Name, Scope: m.GetScope(), Generation: m.GetGeneration(), Authorization: m.GetAuthorization()}, "purpose"); err != nil {
		return nil, err
	}
	l := line{scope: m.GetScope(), purpose: p.Name, proven: b.proven()}
	ref := l.at(m.GetGeneration())
	// Against the listing and not the current generation, which takes the key port to prove: a mark is written while that port is down.
	ctx, err := b.gate(ctx)
	if err != nil {
		return nil, b.failure(ctx, OpMark, p.Name, err, false)
	}
	highest, err := b.highest(ctx, l)
	if err != nil {
		return nil, b.failure(ctx, OpMark, p.Name, err, false)
	}
	if ref.generation > highest {
		// A generation that was never made: nothing to mark.
		return nil, b.refuse(ctx, OpMark, p.Name, connect.CodeInvalidArgument, ReasonGeneration, "generation")
	}
	if err := b.writeMark(ctx, ref); err != nil {
		return nil, b.failure(ctx, OpMark, p.Name, err, false)
	}
	b.staleKeys(func(r keyRef) bool { return r == ref }) // an open under way read the mark before it was written: it is not kept
	b.cache.drop(ref)
	b.observe(ctx, Event{Action: EventMark, Purpose: p.Name, Scope: l.scope, Generation: ref.generation})
	cur, err := b.listed(ctx, l)
	if err != nil {
		return nil, b.failure(ctx, OpMark, p.Name, err, false)
	}
	var r rotation
	if cur == ref.generation {
		if r, err = b.rotateFrom(ctx, l, ref.generation, "compromised"); err != nil {
			return nil, b.failure(ctx, OpMark, p.Name, err, false)
		}
	} else if r, err = b.standing(ctx, l, cur); err != nil {
		r.unread = true // the mark is written and there is a newer generation: the answer does not say finished
	}
	return connect.NewResponse(&sealv1alpha1.MarkCompromisedResponse{Generation: r.generation, Finished: r.finished(), Above: r.above, FarAbove: r.far}), nil
}

// Rewrap runs one rewrap pass: every data key that this instance opens is wrapped for each recipient that lacks a wrap, and keys whose
// wrap for this instance is gone are dropped from the cache. The wraps of a key are written only while this instance's own wrap of it is
// as the pass read it, so a key that an Erase removed meanwhile gets no wrap back. A host runs it on a timer, and after a change of its
// recipients.
//
// With RemoveUnlisted the pass also removes, once the wraps of the listed recipients are written, the wraps of every recipient that the
// list does not hold, for each data key this instance opens: the wraps then match the list. Called again with the same list it does
// nothing. It never removes this instance's own wrap and never leaves a data key with no wrap, and it is refused when the host gave the
// block no list of recipients (docs/seal-block.md, "Removing a recipient").
//
// With DataKeysUnderRoot there are no wraps and no recipients, and the call is refused (failed_precondition, under_root). An erasure or a
// mark made by another instance takes effect here when the cached key ends (CacheTTL), or at Forget.
func (b *Block) Rewrap(ctx context.Context, req *connect.Request[sealv1alpha1.RewrapRequest]) (*connect.Response[sealv1alpha1.RewrapResponse], error) {
	if b.underRoot() {
		return nil, b.refuse(ctx, OpRewrap, "", connect.CodeFailedPrecondition, ReasonUnderRoot, "")
	}
	remove := req.Msg.GetRemoveUnlisted()
	if _, err := b.decide(ctx, Request{Op: OpRewrap}, ""); err != nil {
		return nil, err
	}
	if remove {
		if _, err := b.decide(ctx, Request{Op: OpRewrapRemove}, "remove_unlisted"); err != nil {
			return nil, err
		}
	}
	ctx, err := b.gate(ctx)
	if err != nil {
		return nil, b.failure(ctx, OpRewrap, "", err, false)
	}
	written, removed, err := b.rewrap(ctx, remove)
	if err != nil {
		return nil, b.failure(ctx, OpRewrap, "", err, false)
	}
	return connect.NewResponse(&sealv1alpha1.RewrapResponse{
		Written: uint32(min(written, 1<<31)), //nolint:gosec // bounded by the min
		Removed: uint32(min(removed, 1<<31)), //nolint:gosec // bounded by the min
	}), nil
}
