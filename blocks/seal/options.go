package seal

import (
	"context"
	"crypto/ecdh"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"atoom.id/blocks/seal/internal/names"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// Use is what a purpose of the host's declaration is for.
type Use int

// The uses.
const (
	UseSeal Use = iota + 1 // Seal and Open, under a data key of the purpose
	UseMac                 // Mac, under a data key of the purpose
	UseSign                // Sign and PublicKey, by the purpose's key in the key store
	// UseSignWrapped is SignWrapped: a signing pair that the caller keeps as a blob under the root, opened in the block's memory (record
	// 0050). It is a working purpose (ClassWorking) and never an anchor purpose (record 0049).
	UseSignWrapped
)

func (u Use) String() string {
	switch u {
	case UseSeal:
		return "seal"
	case UseMac:
		return "mac"
	case UseSign:
		return "sign"
	case UseSignWrapped:
		return "sign_wrapped"
	}
	return fmt.Sprintf("Use(%d)", int(u))
}

// Purpose is one purpose that the host declares to the block. The block serves those names and refuses every other (reason purpose).
type Purpose struct {
	// Name is the purpose: 1 to 64 characters of a-z, 0-9 and '-', not beginning or ending with '-' (the names of the key port).
	Name string
	// Use is what it is for.
	Use Use
	// Code names a UseSeal purpose in its envelopes: 1 to 255, one per purpose. It is part of the envelope's authenticated data, so a
	// code must never be given to another purpose while an envelope sealed under it lives. sluis's codes are data 1, evidence 2,
	// cookie 3, grant 4, chain 5, credential 6 and secret 7 (the data key of a KV store).
	Code byte
	// Algorithm is the algorithm of a UseSign purpose's key: purpose.ES384, purpose.ES256 or purpose.RS256. A UseSignWrapped purpose
	// takes purpose.ES384 or purpose.ES256 only.
	Algorithm string
	// Class is the class of a signing purpose (record 0049): ClassAnchor or ClassWorking. A UseSignWrapped purpose must declare
	// ClassWorking: a purpose declared as an anchor purpose refuses a wrapped-key source, so seal.New fails and the host does not start,
	// and a declaration with no class is refused. A UseSign purpose may declare either, or none (the block holds no key of it: its key
	// is the key store's); the other uses declare none.
	Class string
	// Interval is the interval of a UseSignWrapped purpose's generations: DefaultInterval (a day, record 0050) when 0, whole seconds, at
	// least one. A generation is the number of the interval since the epoch (unix milliseconds divided by the interval's milliseconds),
	// the rule of the token block's ring, so every minter and every block agree on it and a generation's start is fixed. The block
	// derives the window in which a pair signs from the generation alone, never from a time the caller gives.
	Interval time.Duration
	// Overlap is how long after its generation ends a UseSignWrapped pair may still sign, 0 to Interval (0 when 0): an allowance for the
	// difference between the clock of the signer and the block's (the token block's ring signs inside the generation, and past its end
	// only within the allowance when this block's clock is behind, so it declares a few seconds, token.SealOverlap, and a longer overlap
	// only lengthens the time that a copied or revoked blob can sign). A pair never signs before its generation starts.
	Overlap time.Duration
	// Slot is the PIV slot of a UseSign purpose on a card (purpose.Declaration.Slot); a card driver requires it (record 0021).
	Slot string
	// CallerGeneration says that the caller of Mac names the generation of a UseMac purpose's key, at least 1 (sluis's pseudonym key,
	// whose generation is an epoch). Without it Mac uses the current generation, as Seal does.
	CallerGeneration bool
	// ReplaceUntrusted lets a Mac of a purpose with CallerGeneration, which has no other generation to move to, write a new key over a
	// proven wrap of this instance that it does not trust: when this instance is the only recipient, the rules allow the call to make a
	// key, the number is not marked compromised and the request does not set existing. Without it, the default, such a call is refused
	// (unavailable, reason wrap) and the item stays. The old key is lost with it, and a wrong setting of the block (a maker that is not
	// listed, another installation name) also makes a good wrap untrusted (docs/seal-block.md, "Proven wraps"). It is refused without
	// CallerGeneration.
	ReplaceUntrusted bool
	// MinGeneration, when not 0, is the least generation of a UseSeal purpose, or a UseMac purpose without CallerGeneration, that the
	// block seals or hashes under, in every scope: at most MaxMinGeneration. It is a base of the rule of the current generation
	// (docs/seal-block.md, "Which generation is the current one"): while the current generation of a line is below it, Seal and Mac are
	// refused (unavailable, reason rotate) until a Rotate makes a generation above it. No call makes a key at this number by itself,
	// except the first key of a line with none, when the least generation is 1. What the lower ones sealed still opens. It comes from
	// the host's configuration and not from the store, and it is never lowered. A number that comes from the rotation of one scope goes
	// into ScopeMinGeneration and not here: here it counts for every scope, and can bring a far generation of another one within 1024.
	MinGeneration uint32
	// ScopeMinGeneration is MinGeneration for one scope of the purpose ("" for the installation's own). The higher of the two counts.
	ScopeMinGeneration map[string]uint32
}

// WrapForm says which wraps the block writes and uses (Options.Wraps).
type WrapForm int

// The forms (docs/seal-block.md, "Proven wraps").
const (
	// WrapsFirstForm writes and reads wraps of the first form, which do not say who made them, and also opens what was sealed under
	// proven wraps. It is the step that every instance of an installation takes before any goes to WrapsProven.
	WrapsFirstForm WrapForm = iota + 1
	// WrapsProven writes proven wraps, and seals, hashes and makes keys with proven wraps alone.
	WrapsProven
)

// DataKeys says where the block's data keys lie (Options.DataKeys, record 0099).
type DataKeys int

// The places.
const (
	// DataKeysWrapped keeps each data key wrapped for the wrapping keys of the installation's instances (ECDH-P384). It is the default.
	DataKeysWrapped DataKeys = iota
	// DataKeysUnderRoot keeps each data key as one blob under a root of the key port (algorithm ROOT): no wrapping key, no key agreement.
	// Data sealed under wrapped keys does not open, and keyed hashes have other values (docs/seal-block.md, "Data keys under the root").
	DataKeysUnderRoot
)

// The classes of a signing purpose (record 0049).
const (
	// ClassAnchor is a purpose that others rely on as a trust anchor: it signs only through the key port's Sign, with a key that is not
	// extractable. It is never signed with a wrapped pair.
	ClassAnchor = "anchor"
	// ClassWorking is a purpose of per-scope working signing pairs, which may be stored as blobs under the root (record 0050).
	ClassWorking = "working"
)

// dataKey says whether the purpose has data keys: UseSeal and UseMac.
func (p Purpose) dataKey() bool { return p.Use == UseSeal || p.Use == UseMac }

// Op is what a call asks of the block, as the rules see it.
type Op string

// The operations.
const (
	OpSeal      Op = "seal"
	OpOpen      Op = "open"
	OpMac       Op = "mac"
	OpSign      Op = "sign"
	OpPublicKey Op = "public_key"
	// OpSignWrapped is asked before the block opens a wrapped pair, on every call, whether or not the pair is cached.
	OpSignWrapped Op = "sign_wrapped"
	// OpRevokeWrapped is asked before the block refuses a wrapped pair from then on and drops it from its memory (RevokeWrapped), with the
	// purpose, the scope, the generation and the kid in the request. The host gates it as it gates OpErase: it is a call that only the
	// owner of the pairs makes.
	OpRevokeWrapped Op = "revoke_wrapped"
	OpRotate        Op = "rotate"
	OpErase         Op = "erase"
	OpRewrap        Op = "rewrap"
	// OpRewrapRemove is asked, after OpRewrap, when a Rewrap also removes the wraps of recipients that are no longer listed.
	OpRewrapRemove Op = "rewrap_remove"
	OpMark         Op = "mark_compromised"
)

// Request is what the rules decide on: one call, or one item of an Open. The block has checked the form of every field before it asks.
type Request struct {
	Op      Op
	Purpose string // empty for OpRewrap and OpRewrapRemove
	// Scope is the scope of the data key: empty for the installation's own, or the host's name (a tenant, a store).
	Scope string
	// Address is the address an envelope is bound to (OpSeal, OpOpen).
	Address []string
	// Label is the label of OpMac.
	Label string
	// Generation is the generation the caller named (OpMac with a caller generation), or 0.
	Generation uint32
	// PairGeneration is the generation of a wrapped pair (OpSignWrapped, OpRevokeWrapped), the key port's uint64. For OpSignWrapped the
	// block has checked that it is inside the purpose's window now; for OpRevokeWrapped it is any generation whose window the block can
	// compute.
	PairGeneration uint64
	// Domain is the domain field of the context the caller named (OpSignWrapped).
	Domain string
	// KeyID is the kid the caller expects (OpSignWrapped), so that a host's rules can refuse a revoked key before the block opens it, and
	// the kid of the pair that OpRevokeWrapped refuses.
	KeyID string
	// Content is what OpSign and OpSignWrapped sign, for a host whose rules check what is signed (sluis signs only what parses for the
	// purpose).
	Content []byte
	// Authorization is the caller's opaque proof (a sealed grant, say); the block never reads it.
	Authorization []byte
}

// Decision is what the rules allow beyond the call itself.
type Decision struct {
	// MayCreate lets the call make the data key of its purpose and scope when none exists (OpSeal, and OpMac). Without it, a call that
	// needs a key that does not exist is refused (permission_denied, reason create), so that a caller cannot plant a key for a scope
	// that the host never made. Open never makes a key.
	MayCreate bool
}

// Rules is the host's rules hook (record 0008: the host supplies the rules). It is asked before every call and for every item of an
// Open. An error refuses the call: a *connect.Error is returned to the caller as it is, and any other error is permission_denied with
// the reason rule. The caller's identity is the host's to find in ctx (a peer from the socket, or what the host's interceptor put
// there); the block knows none.
type Rules interface {
	Decide(ctx context.Context, r Request) (Decision, error)
}

// RulesFunc is a function as Rules.
type RulesFunc func(ctx context.Context, r Request) (Decision, error)

// Decide calls f.
func (f RulesFunc) Decide(ctx context.Context, r Request) (Decision, error) { return f(ctx, r) }

// AllowAll allows every call and lets Seal and Mac make a missing key. It is for tests, and for a host that has decided who may call by
// giving the client to one consumer (an in-process consumer that is the block's only caller).
func AllowAll() Rules {
	return RulesFunc(func(context.Context, Request) (Decision, error) { return Decision{MayCreate: true}, nil })
}

// Recipients is the list of the wrapping public keys that every data key is wrapped for (sluis: the signed list of its KeyPlan). The
// block calls it when it makes a key, at each Rewrap, and when it opens a proven wrap that another instance made: every key of the list is
// trusted to make data keys. So the list comes from the host's configuration or from a document that the host verified, and never as it is
// from the store that holds the wraps. It must hold this instance's own wrapping key, or no key is made. A nil
// Recipients is this instance alone. The block calls it from several calls at once, so it must be safe for calls at the same time, and
// it should return when its context ends.
type Recipients func(ctx context.Context) ([]*ecdh.PublicKey, error)

// Event is a fact the block reports to the host's Observe: an audit fact for a host that keeps them. It names no value and no key.
type Event struct {
	Action     string // EventMake, EventWrap, EventUnwrap, EventErase, EventRotate, EventUntrusted, EventWarning or EventRefuse
	Op         Op     // the call, for EventRefuse
	Purpose    string
	Scope      string
	Generation uint32
	Recipient  string // EventWrap, EventUnwrap, EventUntrusted: the recipient the wrap is for
	Reason     string // EventRefuse: the refusal's reason; EventRotate: "limit" or "compromised" when the block rotated on its own; EventWarning: one of the Warning reasons
	Count      int    // EventMake: the items written (wraps, or the one blob under the root); EventErase: the items deleted

	// PairGeneration is the generation of a wrapped pair (EventOpenPair, EventRevokePair), the key port's uint64.
	PairGeneration uint64
}

// The actions of an Event.
const (
	EventMake   = "data_key.make"   // a data key was made, with its wraps or its blob under the root
	EventWrap   = "wrap.write"      // a wrap was written for a recipient
	EventUnwrap = "wrap.remove"     // a wrap was removed because its recipient is no longer listed
	EventErase  = "wrap.erase"      // the stored data keys of a scope and purpose were deleted
	EventRotate = "data_key.rotate" // Reason "limit" when the seal limit made it
	EventMark   = "generation.compromised"
	// EventOpenPair is a wrapped signing pair opened through the root (one Decrypt): a cache miss of SignWrapped. It names the purpose,
	// the scope and the generation, never the blob or the key.
	EventOpenPair = "wrapped_pair.open"
	// EventRevokePair is a wrapped signing pair that the block now refuses (RevokeWrapped). It names the purpose, the scope and the
	// generation, never the blob or the key.
	EventRevokePair = "wrapped_pair.revoke"
	EventRefuse     = "refusal"
	// EventUntrusted is a wrap for this instance that is not used: a proven wrap that does not prove its maker, or a wrap of the first
	// form that a Rewrap finds does not open. A host alarms on it. It names the purpose, the scope, the generation and the recipient, and is told at most once
	// for a key in each CacheTTL. With DataKeysUnderRoot it is a stored data key that the root does not open; it names no recipient.
	EventUntrusted = "wrap.untrusted"
	// EventWarning is something unusual in the generations of a line. It names the purpose, the scope, a generation and a Reason.
	EventWarning = "generation.warning"
)

// The reasons of an EventWarning, and the generation that the event names with each (docs/seal-block.md, "Which generation is the current
// one").
const (
	// WarningLower is a current generation lower than one that this process has taken: the event names the lower one (0 for none). An
	// Erase made by another instance does this too. It is told once for each time the generation is lower.
	WarningLower = "lower"
	// WarningNotWrapped is a generation near the current one that has wraps and none for this instance: the instance uses an older one
	// that it can open, or, when it can open none, waits and its calls are refused. The event names that generation, at most once for a
	// line in each CacheTTL. With DataKeysUnderRoot there are no wraps and it is never told.
	WarningNotWrapped = "not_wrapped"
	// WarningPassedOver is a generation too far above the others to be used (it still opens what was sealed under it), or, for a line
	// that this process has not seen, the generation that it started from because none was near. It is told once in a process.
	WarningPassedOver = "passed_over"
	// WarningRotate is a generation that is missing: a Seal is refused until a Rotate, or until the generation is there again. The event
	// names the number that is missing, once in a process for a line and number.
	WarningRotate = "rotate"
	// WarningUnfinished is a rotation that made a generation while another stands within 1024 above it: the event names that number. It
	// is the number to put into the scope's least generation (ScopeMinGeneration) before the next Rotate.
	WarningUnfinished = "unfinished"
)

// Options is what a host gives the block.
type Options struct {
	// Keys is a client of the key port: the driver that holds the wrapping key and the signing keys. The host starts it with the
	// declaration of KeyPurposes.
	Keys keyv1alpha1connect.KeyStoreServiceClient
	// Items is a client of the store port, where the wraps are kept. A host may give the block a namespace of its own.
	Items storev1alpha1connect.ItemServiceClient
	// Purposes is the host's declaration.
	Purposes []Purpose
	// Rules is the host's rules hook. It is required: use AllowAll for a test.
	Rules Rules
	// Installation names the installation in every wrap's key derivation (sluis: the boundary), so that a wrap cannot be used in
	// another; with DataKeysUnderRoot, in the context of every data key. 1 to 1024 bytes.
	Installation string
	// DataKeys says where the data keys lie: DataKeysWrapped (the default) or DataKeysUnderRoot. Under the root, WrappingPurpose,
	// WrapDomain, ProvenWrapDomain, Recipients, Wraps, OpenFirstFormUntil and FormerMakers have no meaning and must not be set.
	DataKeys DataKeys
	// DataRootPurpose is the key port's purpose of the root of the data keys (algorithm ROOT), with DataKeysUnderRoot: the block declares
	// it with the operations data_key and decrypt (KeyPurposesUnderRoot). Default DefaultDataRootPurpose. It may name the same key as
	// RootPurpose in the driver, under its own name.
	DataRootPurpose string
	// DataRootKeyID is RootKeyID for the root of the data keys.
	DataRootKeyID string
	// WrappingPurpose is the key port's purpose of the wrapping key (ECDH-P384); default DefaultWrappingPurpose.
	WrappingPurpose string
	// SealDomain is the first part of every envelope's authenticated data; default DefaultSealDomain (sluis's is "sluis-seal-v1").
	SealDomain string
	// WrapDomain is the first part of every wrap's key derivation; default DefaultWrapDomain (sluis's is "sluis-wrap-v1").
	WrapDomain string
	// KeyPrefix starts the key of every item the block writes; default DefaultKeyPrefix. Printable ASCII without a space, ending with
	// '/', at most 128 bytes.
	KeyPrefix string
	// Recipients lists who every data key is wrapped for; nil is this instance alone.
	Recipients Recipients
	// Wraps says which form of wrap the block writes and uses: WrapsFirstForm or WrapsProven. With DataKeysWrapped it is required and has no default,
	// because moving an installation from one to the other is the host's step (docs/seal-block.md, "Moving to proven wraps").
	Wraps WrapForm
	// OpenFirstFormUntil, with WrapsProven, lets Open, and Open alone, fall back to a wrap of the first form when no proven key opens a
	// value, until that time: for a host with values that live long. Zero is never. Such a wrap does not say who made it.
	OpenFirstFormUntil time.Time
	// ProvenWrapDomain is the first part of a proven wrap's key derivation; default DefaultProvenWrapDomain.
	ProvenWrapDomain string
	// FormerMakers are the wrapping public keys of instances that left the list of recipients and whose proven wraps are still to be
	// opened, from the host's configuration. A key that such an instance can use can still make wraps that open here, so it is listed
	// only until every instance has written its own wraps again (Rewrap).
	FormerMakers []*ecdh.PublicKey
	// CacheTTL is how long an opened data key, and the current generation of a key, stay in memory: DefaultCacheTTL when zero, at most
	// MaxCacheTTL. It is also the delay until an Erase on another instance takes effect here, when no Rewrap runs in between.
	CacheTTL time.Duration
	// RootKeyID is the key_id that the root answers with (the ARN for aws-kms), when the host knows it: a Decrypt that answers another
	// key is refused (failed_precondition, reason root), and its plaintext is cleared. When empty the block holds the first key_id that
	// the root answers and refuses another after it, so a root that changes under a running block is noticed; the key port has no call
	// that tells the block the id at the start.
	RootKeyID string
	// RootPurpose is the key port's purpose of the root (algorithm ROOT) that SignWrapped opens its blobs under: the block declares it
	// to its key driver with the operation decrypt (KeyPurposes), as the server of record 0049, which never encrypts. Default
	// DefaultRootPurpose. It matters only when the host declares a UseSignWrapped purpose.
	RootPurpose string
	// WrappedKeyTTL is how long an opened signing pair of SignWrapped stays in memory: DefaultCacheTTL when zero, at most MaxCacheTTL. An
	// entry also ends where its generation's window ends (the generation, the purpose's Interval and Overlap), whichever is first, so a
	// pair is never in memory past its generation (docs/seal-block.md, "Signing with a wrapped pair").
	WrappedKeyTTL time.Duration
	// OpenTimeout is the block's own time limit on each of these, as one span over its calls of the store, of the key port and of
	// Recipients: an open of a data key; a make of one (a rotation's too); the replacement of an untrusted key; a second read of a cached
	// key's mark; a reservation of the seal counter, with the wait for it; an open of a signing pair. The block's other calls run on the
	// caller's context alone, among them the reading of a line that finds its current generation (its listing, and Recipients where it
	// asks), a Rewrap pass, the question whether this instance is the only recipient before an untrusted key is replaced, Erase and
	// MarkCompromised. DefaultOpenTimeout when zero, MinOpenTimeout to MaxOpenTimeout.
	OpenTimeout time.Duration
	// Observe receives the block's facts; none when nil. It is called on the path of the call, so it must be quick.
	Observe func(context.Context, Event)
	// SealsPerGeneration is the most seals one generation of a seal key makes before the block rotates to the next:
	// DefaultSealsPerGeneration when zero, at most MaxSealsPerGeneration (docs/seal-block.md, "The seal limit").
	SealsPerGeneration uint64
	// SealReservation is N, how many seals an instance reserves at once in the durable counter of a generation: one store write per N
	// seals. DefaultSealReservation when zero, at most SealsPerGeneration.
	SealReservation uint32
	// Now is the clock of the cache; time.Now when nil.
	Now func() time.Time
}

// The interval of a wrapped purpose's generation.
const (
	// DefaultInterval is a day (record 0050, the owner's decision).
	DefaultInterval = 24 * time.Hour
	// MaxInterval is a year, so that the interval in seconds is a uint32 and a pair is never meant to sign for longer.
	MaxInterval = 366 * 24 * time.Hour
)

// The defaults and limits of Options.
const (
	DefaultWrappingPurpose = "wrapping"
	DefaultRootPurpose     = "root"
	DefaultDataRootPurpose = "data-root"
	DefaultSealDomain      = "atoom-seal-v1"
	DefaultWrapDomain      = "atoom-wrap-v1"
	// DefaultProvenWrapDomain is the domain of proven wraps.
	DefaultProvenWrapDomain = "atoom-wrap-v2"
	DefaultKeyPrefix        = "seal/"
	DefaultCacheTTL         = 15 * time.Minute
	MaxCacheTTL             = time.Hour
	// DefaultOpenTimeout, MinOpenTimeout and MaxOpenTimeout are the default and the bounds of Options.OpenTimeout.
	DefaultOpenTimeout = 20 * time.Second
	MinOpenTimeout     = time.Second
	MaxOpenTimeout     = time.Minute
	// MaxSealsPerGeneration is the limit of NIST SP 800-38D (section 8.3) for AES-GCM with random 96-bit nonces: 2^32 invocations
	// of one key.
	MaxSealsPerGeneration uint64 = 1 << 32
	// DefaultSealsPerGeneration is half of it: the block rotates with a margin of 2^31 seals, so the probability of a repeated nonce
	// stays below 2^-34 for any one key.
	DefaultSealsPerGeneration uint64 = 1 << 31
	// DefaultSealReservation is N: one store write per 1024 seals, and at most 1024 seals lost from the budget of a generation when an
	// instance stops with a reservation unused.
	DefaultSealReservation uint32 = 1024
)

var (
	scopePattern  = names.Scope
	prefixPattern = names.Prefix
	namePattern   = names.Name
)

// validScope says whether s is a scope: empty (the installation's own), or 1 to 128 of A-Z, a-z, 0-9, '.', '_' and '-', and not "-",
// which stands for the empty scope in keys and key derivations.
func validScope(s string) bool { return s == "" || (s != "-" && scopePattern.MatchString(s)) }

// withDefaults fills the defaults and checks the options. Every problem is named, never a value.
func (o Options) withDefaults() (Options, map[string]Purpose, error) {
	given := o
	underRoot := o.DataKeys == DataKeysUnderRoot
	if underRoot {
		if o.DataRootPurpose == "" {
			o.DataRootPurpose = DefaultDataRootPurpose
		}
	} else {
		if o.WrappingPurpose == "" {
			o.WrappingPurpose = DefaultWrappingPurpose
		}
		if o.WrapDomain == "" {
			o.WrapDomain = DefaultWrapDomain
		}
		if o.ProvenWrapDomain == "" {
			o.ProvenWrapDomain = DefaultProvenWrapDomain
		}
	}
	if o.SealDomain == "" {
		o.SealDomain = DefaultSealDomain
	}
	if o.KeyPrefix == "" {
		o.KeyPrefix = DefaultKeyPrefix
	}
	if o.CacheTTL == 0 {
		o.CacheTTL = DefaultCacheTTL
	}
	if o.WrappedKeyTTL == 0 {
		o.WrappedKeyTTL = DefaultCacheTTL
	}
	if o.OpenTimeout == 0 {
		o.OpenTimeout = DefaultOpenTimeout
	}
	if o.RootPurpose == "" {
		o.RootPurpose = DefaultRootPurpose
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SealsPerGeneration == 0 {
		o.SealsPerGeneration = DefaultSealsPerGeneration
	}
	if o.SealReservation == 0 {
		o.SealReservation = uint32(min(uint64(DefaultSealReservation), o.SealsPerGeneration))
	}
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }
	if o.Keys == nil {
		add("Keys: no client of the key port")
	}
	if o.Items == nil {
		add("Items: no client of the store port")
	}
	if o.Rules == nil {
		add("Rules: the host gives the rules (AllowAll for a test)")
	}
	if o.Installation == "" || len(o.Installation) > 1024 {
		add("Installation: 1 to 1024 bytes")
	}
	if len(o.SealDomain) > 64 || len(o.WrapDomain) > 64 || len(o.ProvenWrapDomain) > 64 {
		add("SealDomain, WrapDomain, ProvenWrapDomain: at most 64 bytes")
	}
	switch o.DataKeys {
	case DataKeysWrapped:
		if o.Wraps != WrapsFirstForm && o.Wraps != WrapsProven {
			add("Wraps: the host says which wraps the block writes, WrapsFirstForm or WrapsProven; there is no default")
		}
		if given.DataRootPurpose != "" || given.DataRootKeyID != "" {
			add("DataRootPurpose, DataRootKeyID: only with DataKeysUnderRoot")
		}
	case DataKeysUnderRoot:
		for _, f := range []struct {
			name string
			set  bool
		}{
			{"WrappingPurpose", given.WrappingPurpose != ""}, {"WrapDomain", given.WrapDomain != ""},
			{"ProvenWrapDomain", given.ProvenWrapDomain != ""}, {"Recipients", given.Recipients != nil}, {"Wraps", given.Wraps != 0},
			{"OpenFirstFormUntil", !given.OpenFirstFormUntil.IsZero()}, {"FormerMakers", len(given.FormerMakers) > 0},
		} {
			if f.set {
				add("%s: it belongs to wrapped data keys, and DataKeysUnderRoot has none", f.name)
			}
		}
		if !namePattern.MatchString(o.DataRootPurpose) || len(o.DataRootPurpose) > purpose.MaxName || (o.DataRootPurpose == o.RootPurpose && hasWrapped(o.Purposes)) {
			add("DataRootPurpose: not a purpose name, or the name of the root purpose")
		}
	default:
		add("DataKeys: DataKeysWrapped or DataKeysUnderRoot")
	}
	if !o.OpenFirstFormUntil.IsZero() && o.Wraps != WrapsProven && !underRoot {
		add("OpenFirstFormUntil: only with WrapsProven")
	}
	o.FormerMakers = slices.Clone(o.FormerMakers)
	for i, k := range o.FormerMakers {
		if k == nil || k.Curve() != ecdh.P384() {
			add("FormerMakers[%d]: not a P-384 public key", i)
		}
	}
	if !prefixPattern.MatchString(o.KeyPrefix) {
		add("KeyPrefix: printable ASCII without a space, ending with '/', at most 128 bytes")
	}
	if o.SealsPerGeneration > MaxSealsPerGeneration {
		add("SealsPerGeneration: at most 2^32 (NIST SP 800-38D)")
	}
	if uint64(o.SealReservation) > o.SealsPerGeneration {
		add("SealReservation: at most SealsPerGeneration")
	}
	if o.CacheTTL < 0 || o.CacheTTL > MaxCacheTTL {
		add("CacheTTL: 0 to %s", MaxCacheTTL)
	}
	if o.WrappedKeyTTL < 0 || o.WrappedKeyTTL > MaxCacheTTL {
		add("WrappedKeyTTL: 0 to %s", MaxCacheTTL)
	}
	if o.OpenTimeout < MinOpenTimeout || o.OpenTimeout > MaxOpenTimeout {
		add("OpenTimeout: 0, or %s to %s", MinOpenTimeout, MaxOpenTimeout)
	}
	if !underRoot && (!namePattern.MatchString(o.WrappingPurpose) || len(o.WrappingPurpose) > purpose.MaxName) {
		add("WrappingPurpose: not a purpose name")
	}
	if !namePattern.MatchString(o.RootPurpose) || len(o.RootPurpose) > purpose.MaxName || o.RootPurpose == o.WrappingPurpose {
		add("RootPurpose: not a purpose name, or the name of the wrapping purpose")
	}
	byName := map[string]Purpose{}
	codes := map[byte]string{}
	if len(o.Purposes) == 0 {
		add("Purposes: the host declared no purpose")
	}
	o.Purposes = slices.Clone(o.Purposes) // the defaults below are the block's, and never written into the host's slice
	for i, p := range o.Purposes {
		where := fmt.Sprintf("Purposes[%d]", i)
		if p.Use != UseSignWrapped && (p.Interval != 0 || p.Overlap != 0) {
			add("%s: only a wrapped sign purpose has an interval and an overlap", where)
		}
		switch {
		case len(p.Name) > purpose.MaxName || !namePattern.MatchString(p.Name):
			add("%s.Name: not a purpose name (1 to 64 of a-z, 0-9 and '-', no '-' at either end)", where)
		case p.Name == o.WrappingPurpose:
			add("%s.Name: the name of the wrapping purpose", where)
		case p.Name == o.RootPurpose && hasWrapped(o.Purposes):
			add("%s.Name: the name of the root purpose", where)
		case underRoot && p.Name == o.DataRootPurpose && hasDataKeys(o.Purposes):
			add("%s.Name: the name of the root of the data keys", where)
		default:
			if _, dup := byName[p.Name]; dup {
				add("%s.Name: declared twice", where)
			}
		}
		if p.ReplaceUntrusted && (p.Use != UseMac || !p.CallerGeneration) {
			add("%s.ReplaceUntrusted: only a mac purpose whose caller names the generation has it", where)
		}
		if p.MinGeneration != 0 && (!p.dataKey() || p.CallerGeneration) {
			add("%s.MinGeneration: only a seal purpose, or a mac purpose whose caller does not name the generation, has one", where)
		}
		if p.MinGeneration > MaxMinGeneration {
			add("%s.MinGeneration: at most %d", where, MaxMinGeneration)
		}
		if len(p.ScopeMinGeneration) != 0 && (!p.dataKey() || p.CallerGeneration) {
			add("%s.ScopeMinGeneration: only a seal purpose, or a mac purpose whose caller does not name the generation, has one", where)
		}
		for _, scope := range slices.Sorted(maps.Keys(p.ScopeMinGeneration)) {
			if g := p.ScopeMinGeneration[scope]; !validScope(scope) || g == 0 || g > MaxMinGeneration {
				add("%s.ScopeMinGeneration[%q]: a scope, with a number from 1 to %d", where, scope, MaxMinGeneration)
			}
		}
		p.ScopeMinGeneration = maps.Clone(p.ScopeMinGeneration) // the block's own, as the slice is
		o.Purposes[i] = p
		switch p.Use {
		case UseSeal:
			if p.Code == 0 {
				add("%s.Code: a seal purpose needs a code, 1 to 255", where)
			} else if other, dup := codes[p.Code]; dup && other != p.Name {
				add("%s.Code: the code of another purpose", where)
			}
			codes[p.Code] = p.Name
			if p.Algorithm != "" || p.CallerGeneration || p.Slot != "" || p.Class != "" {
				add("%s: a seal purpose has a code and nothing else", where)
			}
		case UseMac:
			if p.Code != 0 || p.Algorithm != "" || p.Slot != "" || p.Class != "" {
				add("%s: a mac purpose has no code, algorithm, slot or class", where)
			}
		case UseSign:
			if purpose.DigestLen(p.Algorithm) == 0 {
				add("%s.Algorithm: ES384, ES256 or RS256", where)
			}
			if p.Code != 0 || p.CallerGeneration {
				add("%s: a sign purpose has an algorithm, and a slot or none", where)
			}
			if p.Class != "" && p.Class != ClassAnchor && p.Class != ClassWorking {
				add("%s.Class: anchor or working", where)
			}
		case UseSignWrapped:
			if p.Algorithm != purpose.ES384 && p.Algorithm != purpose.ES256 {
				add("%s.Algorithm: ES384 or ES256", where)
			}
			if p.Code != 0 || p.CallerGeneration || p.Slot != "" {
				add("%s: a wrapped sign purpose has an algorithm and a class, and nothing else", where)
			}
			switch p.Class {
			case ClassWorking:
			case ClassAnchor:
				add("%s.Class: an anchor purpose signs with a key that is not extractable and refuses a wrapped-key source (record 0049)", where)
			case "":
				add("%s.Class: a signing purpose declares its class, and there is no default (record 0049): working", where)
			default:
				add("%s.Class: anchor or working", where)
			}
			if p.Interval == 0 {
				p.Interval = DefaultInterval
			}
			if p.Interval < time.Second || p.Interval%time.Second != 0 || p.Interval > MaxInterval {
				add("%s.Interval: whole seconds, one second to %s", where, MaxInterval)
			}
			if p.Overlap < 0 || p.Overlap > p.Interval || p.Overlap%time.Second != 0 {
				add("%s.Overlap: whole seconds, 0 to the interval", where)
			}
			o.Purposes[i] = p
		default:
			add("%s.Use: UseSeal, UseMac, UseSign or UseSignWrapped", where)
		}
		byName[p.Name] = p
	}
	if len(problems) > 0 {
		return o, nil, fmt.Errorf("seal: the options: %w", errors.Join(problems...))
	}
	return o, byName, nil
}

// KeyPurposes is the block's declaration to its key driver (record 0016, the B13 API): the wrapping purpose (ECDH-P384, agree) and each
// signing purpose of the host's declaration with its algorithm and slot. The data-key purposes are not the key store's: a data key is
// made by the block and kept only wrapped. The host passes the result, with any purposes of its own, to the driver it starts
// (Options.Purposes of key/software, key/awskms and key/yubikeypiv, or the --purposes file of a thin main). The wrapping declaration
// names no slot: a host that gives it to a card driver sets its Slot (out[0]) first, as the card driver takes no slot from a reference map.
//
// When the host declares a UseSignWrapped purpose, the declaration also holds the root, DefaultRootPurpose (algorithm ROOT), allowed
// "decrypt" only: the block is the server of record 0049 and never encrypts. KeyPurposesRoot names the root.
func KeyPurposes(wrappingPurpose string, purposes []Purpose) []purpose.Declaration {
	return KeyPurposesRoot(wrappingPurpose, DefaultRootPurpose, purposes)
}

// KeyPurposesRoot is KeyPurposes for a host that names its root (Options.RootPurpose). The root is declared only when a purpose is
// UseSignWrapped, and then it is the last declaration. A host whose minter runs on the same driver adds "encrypt" to it for the minter,
// or declares the root twice on two drivers; the block asks for "decrypt" only.
func KeyPurposesRoot(wrappingPurpose, rootPurpose string, purposes []Purpose) []purpose.Declaration {
	if wrappingPurpose == "" {
		wrappingPurpose = DefaultWrappingPurpose
	}
	if rootPurpose == "" {
		rootPurpose = DefaultRootPurpose
	}
	out := []purpose.Declaration{{Name: wrappingPurpose, Algorithm: purpose.ECDHP384, Operations: []purpose.Operation{purpose.Agree}}}
	for _, p := range purposes {
		if p.Use == UseSign {
			out = append(out, purpose.Declaration{Name: p.Name, Algorithm: p.Algorithm, Operations: []purpose.Operation{purpose.Sign}, Slot: p.Slot})
		}
	}
	if hasWrapped(purposes) {
		out = append(out, purpose.Declaration{Name: rootPurpose, Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Decrypt}})
	}
	return out
}

// KeyPurposesUnderRoot is the block's declaration with DataKeysUnderRoot: each signing purpose, the root of the pairs as in
// KeyPurposesRoot when a purpose is UseSignWrapped, and, when a purpose has data keys, last the root of the data keys (algorithm ROOT),
// allowed "data_key" and "decrypt" (record 0099). There is no wrapping purpose. Empty names are the defaults.
func KeyPurposesUnderRoot(dataRootPurpose, rootPurpose string, purposes []Purpose) []purpose.Declaration {
	if dataRootPurpose == "" {
		dataRootPurpose = DefaultDataRootPurpose
	}
	// The declaration of the wrapped form, less its wrapping purpose, which is the first.
	out := KeyPurposesRoot("", rootPurpose, purposes)[1:]
	if hasDataKeys(purposes) {
		out = append(out, purpose.Declaration{Name: dataRootPurpose, Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.DataKey, purpose.Decrypt}})
	}
	return out
}

// hasDataKeys says whether the host declared a purpose with data keys.
func hasDataKeys(purposes []Purpose) bool { return slices.ContainsFunc(purposes, Purpose.dataKey) }

// hasWrapped says whether the host declared a UseSignWrapped purpose.
func hasWrapped(purposes []Purpose) bool {
	return slices.ContainsFunc(purposes, func(p Purpose) bool { return p.Use == UseSignWrapped })
}
