// Package pair seals a small key for a pair of keys and opens it again: ML-KEM-1024, which is meant to hold against a quantum computer,
// together with ECDH on P-384, which a card can hold. Whoever wants to open must break both (record 0081, section 2).
//
//	to, err := pair.NewPublic(mlkem1024, p384)              // two public halves, 1568 and 97 octets
//	encapsulated, sealed, err := to.Seal(binding, dataKey)  // public keys are enough to seal
//
//	own, err := pair.NewPrivate(seed, p384, agree)          // the seed in software, the P-384 half behind a function
//	dataKey, err := own.Open(ctx, binding, encapsulated, sealed)
//
// The P-384 private key never comes here: Open asks for one key agreement (Agree), which a card, another process or a key in memory
// (Software) answers.
//
// The form is HPKE (RFC 9180, base mode) with the KEM MLKEM1024-P384 of a draft, HKDF-SHA384 and AES-256-GCM; docs/README.md has it on
// one page, and testdata has test vectors that are never edited. Form names it, draft included. The name is bound into every sealed key,
// so a key that was sealed under one form never opens under another.
//
// Public keys are enough for Seal, so a key that Open opened proves nothing about its origin. Where the recipient must know who sealed,
// the maker seals with its own pair (Private.SealTo) and the recipient names it (Private.OpenFrom); that form is FormProven.
//
// What it does not do: it keeps no key, makes none, and knows no file and no store.
package pair

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Form is the name of the form that Seal writes and Open reads, version included. It stands for the exact draft: MLKEM1024-P384 of
// draft-ietf-hpke-pq-05. When the draft changes, the new form gets a new name, with the same keys, and this one can still be opened. A
// host stores the name beside the sealed key and refuses one that it does not know.
const Form = "atoom-key-pair-v1"

// The lengths, in octets.
const (
	SeedSize         = 64                       // the private ML-KEM-1024 half: the seed of FIPS 203, d and then z
	MLKEM1024Size    = 1568                     // the public ML-KEM-1024 half: the encapsulation key of FIPS 203
	P384Size         = 97                       // the public P-384 half: the uncompressed point, 0x04 | X | Y
	PublicSize       = MLKEM1024Size + P384Size // both public halves, ML-KEM first
	EncapsulatedSize = 1568 + 97                // the sealed key of the pair: the ML-KEM ciphertext, then a fresh P-384 point
	Overhead         = 16                       // what sealing adds to the key: the tag of AES-256-GCM
	MaxKeySize       = 4096                     // the longest key that Seal takes

	agreedSize = 48 // the shared secret of P-384: the X coordinate
)

var (
	// ErrPublic is a public half that is not a key of its kind.
	ErrPublic = errors.New("pair: not a public key of the pair")
	// ErrPrivate is a seed of the wrong length, or a P-384 half that is not on P-384 or has no Agree.
	ErrPrivate = errors.New("pair: not a private key of the pair")
	// ErrSize is a key to seal that is empty or too long, or an empty binding.
	ErrSize = errors.New("pair: nothing to seal, too much, or no binding")
	// ErrOpen is a sealed key that this pair does not open: another pair, another binding, another form or a changed octet. Which one it
	// is cannot be told.
	ErrOpen = errors.New("pair: the sealed key does not open")
	// ErrAgree is an agreement that gave no shared secret of P-384. The error of Agree itself, when it gave one, is wrapped beside it.
	ErrAgree = errors.New("pair: no key agreement")
)

// Public is the two public halves. It is safe for concurrent use.
type Public struct {
	key hpke.PublicKey
	raw []byte
}

// NewPublic joins the two public halves: the ML-KEM-1024 encapsulation key and the uncompressed P-384 point.
func NewPublic(mlkem1024, p384 []byte) (*Public, error) {
	if len(mlkem1024) != MLKEM1024Size || len(p384) != P384Size {
		return nil, fmt.Errorf("%w: %d and %d octets, not %d and %d", ErrPublic, len(mlkem1024), len(p384), MLKEM1024Size, P384Size)
	}
	return ParsePublic(slices.Concat(mlkem1024, p384))
}

// ParsePublic reads both halves in one piece, as Bytes gives them.
func ParsePublic(raw []byte) (*Public, error) {
	key, err := hpke.MLKEM1024P384().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPublic, err)
	}
	return &Public{key: key, raw: bytes.Clone(raw)}, nil
}

// whole reports whether the value came from NewPublic or ParsePublic. The zero value holds no key.
func (p *Public) whole() bool { return p != nil && len(p.raw) == PublicSize }

// Bytes is both halves in one piece, ML-KEM first (PublicSize octets).
func (p *Public) Bytes() []byte { return bytes.Clone(p.raw) }

// MLKEM1024 is the ML-KEM-1024 half.
func (p *Public) MLKEM1024() []byte { return bytes.Clone(p.raw[:MLKEM1024Size]) }

// P384 is the P-384 half, an uncompressed point.
func (p *Public) P384() []byte { return bytes.Clone(p.raw[MLKEM1024Size:]) }

// Equal reports whether both halves are the same.
func (p *Public) Equal(other *Public) bool { return other != nil && bytes.Equal(p.raw, other.raw) }

// Label names the pair in a list of recipients: the lower-case base32, without padding, of the SHA-256 of Bytes (52 characters). It is
// not secret, and it stays the same when the form changes.
func (p *Public) Label() string {
	sum := sha256.Sum256(p.raw)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// Seal seals a small key for the pair, bound to some octets of the caller: Open gives it back only with the same ones. The binding is
// required, is not secret and is not stored here; it says what the key is for, in a way that two uses can never give the same octets (fields with
// their lengths). A sealed key is fresh each time, also for the same input.
func (p *Public) Seal(binding, key []byte) (encapsulated, sealed []byte, err error) {
	if !p.whole() {
		return nil, nil, ErrPublic
	}
	if len(binding) == 0 || len(key) == 0 || len(key) > MaxKeySize {
		return nil, nil, ErrSize
	}
	encapsulated, s, err := hpke.NewSender(p.key, hpke.HKDFSHA384(), hpke.AES256GCM(), info(binding))
	if err != nil {
		return nil, nil, fmt.Errorf("pair: %w", err)
	}
	if sealed, err = s.Seal(nil, key); err != nil {
		return nil, nil, fmt.Errorf("pair: %w", err)
	}
	return encapsulated, sealed, nil
}

// info is the info of HPKE: the name of the form, one zero octet, the binding. No form has a zero octet in its name, so two forms never
// give the same info.
func info(binding []byte) []byte { return formInfo(Form, binding) }

func formInfo(form string, rest []byte) []byte { return slices.Concat([]byte(form), []byte{0}, rest) }

// Agree is one key agreement on P-384 by whoever holds the private half: it returns the shared secret, the 48 octets of the X coordinate.
// The context is the one of Open. The caller owns the result, and Open overwrites it.
type Agree func(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error)

// Software is the Agree of a private key in memory.
func Software(key *ecdh.PrivateKey) Agree {
	return func(_ context.Context, peer *ecdh.PublicKey) ([]byte, error) { return key.ECDH(peer) }
}

// Private is a pair that opens: the ML-KEM half in memory and the P-384 half behind Agree. It is safe for concurrent use when Agree is.
type Private struct {
	pq     *mlkem.DecapsulationKey1024
	point  *ecdh.PublicKey
	agree  Agree
	public *Public
}

// NewPrivate joins the seed of the ML-KEM-1024 half with the P-384 half: its public key and the function that agrees with the private
// one. It does not call agree. A caller that knows the pair it expects compares Public with it before it opens anything: a wrong seed or
// a wrong card shows only there, or as ErrOpen.
//
// The caller may wipe the seed afterwards. The key made from it stays in memory as long as the Private does, and Go does not wipe it.
func NewPrivate(seed []byte, p384 *ecdh.PublicKey, agree Agree) (*Private, error) {
	if p384 == nil || p384.Curve() != ecdh.P384() || agree == nil {
		return nil, fmt.Errorf("%w: the P-384 half", ErrPrivate)
	}
	pq, err := mlkem.NewDecapsulationKey1024(seed)
	if err != nil {
		return nil, fmt.Errorf("%w: the seed of the ML-KEM-1024 half", ErrPrivate)
	}
	public, err := NewPublic(pq.EncapsulationKey().Bytes(), p384.Bytes())
	if err != nil {
		return nil, err
	}
	return &Private{pq: pq, point: p384, agree: agree, public: public}, nil
}

// Public is the two public halves of the pair.
func (k *Private) Public() *Public { return k.public }

// Open opens a sealed key with the binding it was sealed with. It asks for one key agreement, and only when both parts have a possible
// length and the encapsulated key holds a point of P-384. A sealed key that does not open is ErrOpen; an agreement that failed is ErrAgree with
// the error of Agree, so a caller can tell a card that was not touched from a key that is not its own. The caller wipes the result.
func (k *Private) Open(ctx context.Context, binding, encapsulated, sealed []byte) ([]byte, error) {
	if len(binding) == 0 {
		return nil, ErrSize
	}
	if len(encapsulated) != EncapsulatedSize || len(sealed) <= Overhead || len(sealed) > MaxKeySize+Overhead {
		return nil, ErrOpen
	}
	r, err := k.recipient(ctx, encapsulated, hpke.AES256GCM(), info(binding))
	if err != nil {
		return nil, err
	}
	key, err := r.Open(nil, sealed)
	if err != nil {
		return nil, ErrOpen
	}
	return key, nil
}

// recipient is the receiving side of HPKE for an encapsulated key of the right length. It asks for one agreement.
func (k *Private) recipient(ctx context.Context, encapsulated []byte, aead hpke.AEAD, info []byte) (*hpke.Recipient, error) {
	half := &elsewhere{ctx: ctx, k: k}
	defer half.wipe()
	private, err := hpke.NewHybridPrivateKey(k.pq, half)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPrivate, err)
	}
	r, err := hpke.NewRecipient(encapsulated, private, hpke.HKDFSHA384(), aead, info)
	if half.err != nil {
		return nil, half.err
	}
	if err != nil {
		return nil, ErrOpen
	}
	return r, nil
}

// elsewhere is the P-384 half of one Open, as crypto/hpke wants it. It keeps the error of Agree, which must not become ErrOpen.
type elsewhere struct {
	ctx    context.Context
	k      *Private
	secret []byte
	err    error
}

func (e *elsewhere) PublicKey() *ecdh.PublicKey { return e.k.point }
func (e *elsewhere) Curve() ecdh.Curve          { return ecdh.P384() }

func (e *elsewhere) ECDH(peer *ecdh.PublicKey) ([]byte, error) {
	e.secret, e.err = e.k.agreed(e.ctx, peer)
	return e.secret, e.err
}

func (e *elsewhere) wipe() { clear(e.secret) }
