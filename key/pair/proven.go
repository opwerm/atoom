package pair

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"math"
)

// FormProven is the name of the form that SealTo writes and OpenFrom reads, version included: Form with the maker's P-384 key mixed in. It
// uses the same keys and has the same lengths, and neither form opens as the other. docs/proven.md has it on one page.
const FormProven = "atoom-key-pair-proven-v1"

// makerContext is the exporter context of the secret that HPKE gives to a proven key.
const makerContext = "maker"

// SealTo seals a small key for another pair, or for this one, and proves that this pair made it: the maker's P-384 half agrees with the
// recipient's, which asks for one agreement (Agree). Only OpenFrom with this pair's public halves opens it. The binding is as in
// Public.Seal. An agreement that failed is ErrAgree with the error of Agree.
//
// A pair whose Agree answers for another key than its public half gets no error here and seals something that never opens. A maker sees it when
// it seals a key for itself, once at its start, and opens it. A host that replaces a sealed key keeps the old one until the recipient has
// opened the new one.
func (k *Private) SealTo(ctx context.Context, to *Public, binding, key []byte) (encapsulated, sealed []byte, err error) {
	if !to.whole() {
		return nil, nil, ErrPublic
	}
	if !provenBinding(binding) || len(key) == 0 || len(key) > MaxKeySize {
		return nil, nil, ErrSize
	}
	encapsulated, s, err := hpke.NewSender(to.key, hpke.HKDFSHA384(), hpke.ExportOnly(), provenInfo(k.public, to, binding))
	if err != nil {
		return nil, nil, fmt.Errorf("pair: %w", err)
	}
	gcm, err := k.provenCipher(ctx, to, encapsulated, s.Export)
	if err != nil {
		return nil, nil, err
	}
	return encapsulated, gcm.Seal(nil, make([]byte, gcm.NonceSize()), key, nil), nil //nolint:gosec // the key is used once (provenCipher)
}

// OpenFrom opens what SealTo of the maker sealed for this pair, with the binding it was sealed with. The caller takes the maker from what
// it trusts, its configuration for instance, and never from where the sealed key lies: a label stored beside the key may only choose from
// that list. It asks for two agreements, and for none when a part has no possible length or the encapsulated key holds no point of P-384.
// Another maker is ErrOpen, as everything else that does not open. The caller wipes the result.
//
// Where the maker must be known, call OpenFrom alone. The caller's configuration decides that, never the name of a form that is
// stored beside the key.
//
// Whoever can use this pair's own P-384 half, once is enough, can make keys that open here under a maker's name: it proves the maker to this
// pair, and to nobody else. docs/proven.md says what else the caller must do.
func (k *Private) OpenFrom(ctx context.Context, maker *Public, binding, encapsulated, sealed []byte) ([]byte, error) {
	if !maker.whole() {
		return nil, ErrPublic
	}
	if !provenBinding(binding) {
		return nil, ErrSize
	}
	if len(encapsulated) != EncapsulatedSize || len(sealed) <= Overhead || len(sealed) > MaxKeySize+Overhead {
		return nil, ErrOpen
	}
	r, err := k.recipient(ctx, encapsulated, hpke.ExportOnly(), provenInfo(maker, k.public, binding))
	if err != nil {
		return nil, err
	}
	gcm, err := k.provenCipher(ctx, maker, encapsulated, r.Export)
	if err != nil {
		return nil, err
	}
	key, err := gcm.Open(nil, make([]byte, gcm.NonceSize()), sealed, nil)
	if err != nil {
		return nil, ErrOpen
	}
	return key, nil
}

// provenCipher is the cipher of the one message of a proven key: its key is made of the secret of HPKE, which only the recipient's two halves
// give, and of the agreement of the maker's and the recipient's P-384 halves. The nonce is zero, because the encapsulated key is fresh and
// so is the key made with it.
//
// The agreement of two pairs is the same for every key between them. Who read it could name the one to the other, so it is asked for each
// time, never kept, and wiped here.
func (k *Private) provenCipher(ctx context.Context, other *Public, encapsulated []byte, export func(string, int) ([]byte, error)) (cipher.AEAD, error) {
	first, err := export(makerContext, agreedSize)
	if err != nil {
		return nil, fmt.Errorf("pair: %w", err)
	}
	defer clear(first)
	peer, err := ecdh.P384().NewPublicKey(other.raw[MLKEM1024Size:])
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPublic, err)
	}
	second, err := k.agreed(ctx, peer)
	defer clear(second)
	if err != nil {
		return nil, err
	}
	both := make([]byte, 0, 2*agreedSize)
	both = append(append(both, first...), second...)
	defer clear(both)
	key, err := hkdf.Key(sha512.New384, both, nil, string(formInfo(FormProven, encapsulated)), 32)
	if err != nil {
		return nil, fmt.Errorf("pair: %w", err)
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("pair: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("pair: %w", err)
	}
	return gcm, nil
}

// provenBinding reports whether the binding is there and its length fits the four octets that say it.
func provenBinding(binding []byte) bool {
	return len(binding) > 0 && uint64(len(binding)) <= math.MaxUint32
}

// provenInfo is the info of HPKE for a proven key: the form, a zero octet, and the maker's public pair, the recipient's and the binding,
// each after the four octets of its length.
func provenInfo(maker, recipient *Public, binding []byte) []byte {
	var fields []byte
	for _, f := range [][]byte{maker.raw, recipient.raw, binding} {
		fields = binary.BigEndian.AppendUint32(fields, uint32(len(f))) //nolint:gosec // provenBinding
		fields = append(fields, f...)
	}
	return formInfo(FormProven, fields)
}

// agreed asks for one agreement and holds the answer to its length. A short answer comes back beside the error, for the caller to wipe.
func (k *Private) agreed(ctx context.Context, peer *ecdh.PublicKey) ([]byte, error) {
	secret, err := k.agree(ctx, peer)
	switch {
	case err != nil:
		return secret, fmt.Errorf("%w: %w", ErrAgree, err)
	case len(secret) != agreedSize:
		return secret, fmt.Errorf("%w: %d octets, not %d", ErrAgree, len(secret), agreedSize)
	}
	return secret, nil
}
