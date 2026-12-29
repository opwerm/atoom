package wrap

import (
	"crypto/aes"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha512"
	"errors"

	josecipher "github.com/go-jose/go-jose/v4/cipher"
)

// A proven wrap says who made it. Beside the ephemeral key it takes the static key of its maker, the one-pass unified model C(1e, 2s) of
// NIST SP 800-56A: only who can use the maker's private key, or the recipient's, can make one that opens.
//
//	Ze   = ECDH(ephemeral, recipient)
//	Zs   = ECDH(maker, recipient)
//	KEK  = HKDF-SHA384(Ze | Zs, no salt, info)
//	info = domain | the parts of Context as in Context.info | maker label | ephemeral | recipient | maker public keys, each with its length
//
// Zs is the same for each wrap of a pair of keys. Who reads it once can make wraps without the keys, so a caller never keeps it: it is
// asked of the key store for each wrap and cleared after.

// secretLen is the length of the x-coordinate of a P-384 point: what ECDH gives.
const secretLen = 48

var errProven = errors.New("wrap: cannot unwrap")

// Parties are the public keys of a proven wrap, and the maker's label.
type Parties struct {
	Maker           string // the label of the maker's wrapping key
	MakerPublic     *ecdh.PublicKey
	RecipientPublic *ecdh.PublicKey
}

func (c Context) provenInfo(p Parties, ephemeral []byte) []byte {
	b := appendString(c.info(), p.Maker)
	b = appendString(b, string(ephemeral))
	b = appendString(b, string(p.RecipientPublic.Bytes()))
	return appendString(b, string(p.MakerPublic.Bytes()))
}

func (c Context) provenKEK(p Parties, ephemeral, ze, zs []byte) ([]byte, error) {
	if len(ze) != secretLen || len(zs) != secretLen {
		return nil, errors.New("wrap: a shared secret has the wrong length")
	}
	z := make([]byte, 0, 2*secretLen)
	z = append(z, ze...)
	z = append(z, zs...)
	defer clear(z)
	return hkdf.Key(sha512.New384, z, nil, string(c.provenInfo(p, ephemeral)), kekLen)
}

func (p Parties) check() error {
	if p.Maker == "" || p.MakerPublic == nil || p.RecipientPublic == nil ||
		p.MakerPublic.Curve() != ecdh.P384() || p.RecipientPublic.Curve() != ecdh.P384() {
		return errors.New("wrap: the parties of a proven wrap are its maker's label and two P-384 keys")
	}
	return nil
}

// MakeProven wraps dataKey for the recipient of p. zs is ECDH(maker, recipient), from the key store that holds the maker's key; the
// caller clears it. It returns the ephemeral public key (SEC1 uncompressed) and the wrapped key.
func MakeProven(c Context, p Parties, zs, dataKey []byte) (ephemeralPublic, wrapped []byte, err error) {
	if err := p.check(); err != nil {
		return nil, nil, err
	}
	if len(dataKey) != DataKeyLen {
		return nil, nil, errors.New("wrap: data key is not 32 bytes")
	}
	eph, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	ze, err := eph.ECDH(p.RecipientPublic)
	if err != nil {
		return nil, nil, err
	}
	defer clear(ze)
	ephemeralPublic = eph.PublicKey().Bytes()
	kek, err := c.provenKEK(p, ephemeralPublic, ze, zs)
	if err != nil {
		return nil, nil, err
	}
	defer clear(kek)
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, nil, err
	}
	wrapped, err = josecipher.KeyWrap(block, dataKey)
	if err != nil {
		return nil, nil, err
	}
	return ephemeralPublic, wrapped, nil
}

// OpenProven opens a proven wrap: ze is ECDH(recipient, ephemeral) and zs is ECDH(recipient, maker), both from the key store that holds
// the recipient's key. The caller takes the maker's public key from what it trusts, never from the wrap. A wrap by another maker, for
// another recipient or context, or changed in any byte, is one error that says nothing more.
func OpenProven(c Context, p Parties, ephemeralPublic, ze, zs, wrapped []byte) ([]byte, error) {
	if err := p.check(); err != nil {
		return nil, err
	}
	if _, err := ParsePublic(ephemeralPublic); err != nil {
		return nil, errProven
	}
	kek, err := c.provenKEK(p, ephemeralPublic, ze, zs)
	if err != nil {
		return nil, err
	}
	defer clear(kek)
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	key, err := josecipher.KeyUnwrap(block, wrapped)
	if err != nil {
		return nil, errProven
	}
	if len(key) != DataKeyLen {
		clear(key)
		return nil, errProven
	}
	return key, nil
}
