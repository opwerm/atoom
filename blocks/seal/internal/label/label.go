// Package label is the label of a wrapping public key: how the block, and the file of its wraps, name a key.
package label

import (
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"strings"
)

// Recipient is the label of a wrapping public key in the keys of its wraps and in their key derivation: the lower-case base32, without
// padding, of its RFC 7638 thumbprint (52 characters). It is sluis key@'s label, so a wrap that sluis made keeps its name.
func Recipient(pub *ecdh.PublicKey) string {
	sum := Thumbprint("P-384", pub.Bytes())
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// Thumbprint is the RFC 7638 thumbprint of an EC key on the named curve, from its uncompressed point (0x04 | X | Y): SHA-256 of the JSON
// object with the members crv, kty, x and y in that order and no white space, the coordinates at the full length of the curve (RFC 7518,
// section 6.2.1.2).
func Thumbprint(crv string, point []byte) [32]byte {
	n := (len(point) - 1) / 2
	enc := base64.RawURLEncoding
	j := `{"crv":"` + crv + `","kty":"EC","x":"` + enc.EncodeToString(point[1:1+n]) + `","y":"` + enc.EncodeToString(point[1+n:]) + `"}`
	return sha256.Sum256([]byte(j))
}
