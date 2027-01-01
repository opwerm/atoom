package seal

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"

	"atoom.id/blocks/seal/internal/label"
)

// recipientLabel is the label of a wrapping public key in the keys of its wraps and in their key derivation (label.Recipient).
func recipientLabel(pub *ecdh.PublicKey) string { return label.Recipient(pub) }

// jwkThumbprint is the RFC 7638 thumbprint of an EC key on the named curve, from its uncompressed point (0x04 | X | Y).
func jwkThumbprint(crv string, point []byte) [32]byte { return label.Thumbprint(crv, point) }

// parseP384 reads a SubjectPublicKeyInfo in DER that holds a P-384 key, as the key port gives the wrapping key.
func parseP384(spki []byte) (*ecdh.PublicKey, error) {
	k, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return nil, errors.New("seal: the wrapping key does not parse")
	}
	ec, ok := k.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("seal: the wrapping key is not an EC key")
	}
	pub, err := ec.ECDH()
	if err != nil || pub.Curve() != ecdh.P384() {
		return nil, errors.New("seal: the wrapping key is not on P-384")
	}
	return pub, nil
}
