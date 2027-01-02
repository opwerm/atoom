package piv

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"math/big"
)

// The public key of a slot as GET METADATA gives it, inside its tag 04: 81 <modulus> 82 <exponent> for RSA, 86 <point> for a curve, as
// GENERATE answers a new key inside 7F49.

// The algorithms of keys that the driver reads and never makes or uses.
const (
	AlgRSA1024 byte = 0x06
	AlgRSA2048 byte = 0x07
	AlgRSA3072 byte = 0x05
	AlgRSA4096 byte = 0x16
	AlgEd25519 byte = 0xE0
	AlgX25519  byte = 0xE1
)

// PublicKey reads the public key of a slot of the algorithm alg from what is inside the tag 04: an *ecdsa.PublicKey, an *rsa.PublicKey, an
// ed25519.PublicKey or an *ecdh.PublicKey (X25519). ok is false for an algorithm that it does not know and for bytes that are no key of it.
func PublicKey(alg byte, public []byte) (key crypto.PublicKey, ok bool) {
	tags, err := readAll(public)
	if err != nil {
		return nil, false
	}
	switch alg {
	case AlgECCP256, AlgECCP384:
		curve := elliptic.P256()
		if alg == AlgECCP384 {
			curve = elliptic.P384()
		}
		k, err := ecdsa.ParseUncompressedPublicKey(curve, tags[0x86])
		if err != nil {
			return nil, false
		}
		return k, true
	case AlgRSA1024, AlgRSA2048, AlgRSA3072, AlgRSA4096:
		bits := map[byte]int{AlgRSA1024: 1024, AlgRSA2048: 2048, AlgRSA3072: 3072, AlgRSA4096: 4096}[alg]
		n, e := new(big.Int).SetBytes(tags[0x81]), new(big.Int).SetBytes(tags[0x82])
		if n.BitLen() != bits || e.BitLen() < 2 || e.BitLen() > 31 || e.Bit(0) == 0 {
			return nil, false
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, true
	case AlgEd25519:
		if len(tags[0x86]) != ed25519.PublicKeySize {
			return nil, false
		}
		return ed25519.PublicKey(tags[0x86]), true
	case AlgX25519:
		k, err := ecdh.X25519().NewPublicKey(tags[0x86])
		if err != nil {
			return nil, false
		}
		return k, true
	}
	return nil, false
}
