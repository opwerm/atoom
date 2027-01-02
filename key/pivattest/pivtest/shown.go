package pivtest

import (
	"bytes"
	"fmt"
)

// A key that other software put on the card, such as an RSA, Ed25519 or X25519 key, or an imported one: the card only shows it. There is
// no private key behind it.

// Shown is what the card states of a key that a test puts into a slot with PutShownKey. The card gives every field out as it is.
type Shown struct {
	Algorithm  byte // tag 01 of GET METADATA
	PIN, Touch byte // tag 02
	Origin     byte // tag 03: 01 generated on the card, 02 imported
	// Public is the inside of tag 04 of GET METADATA, for example 81 <the modulus> 82 <the exponent>, or 86 <the point>. Empty: the
	// metadata has no tag 04.
	Public []byte
	// Attestation is what ATTEST of the slot answers. Empty: 6A82.
	Attestation []byte
}

// PutShownKey puts a key that can be looked at and not used into a key slot. A key that was there is gone. It panics for a byte that is no
// key slot. GENERAL AUTHENTICATE with such a key is refused with 6A80.
func (card *Card) PutShownKey(slot byte, s Shown) {
	if slotObject(slot) == 0 {
		panic(fmt.Sprintf("pivtest: %02X is no key slot", slot))
	}
	c := card.st()
	c.mu.Lock()
	defer c.mu.Unlock()
	s.Public, s.Attestation = bytes.Clone(s.Public), bytes.Clone(s.Attestation)
	c.slots[slot] = &slotKey{alg: s.Algorithm, pin: s.PIN, touch: s.Touch, shown: &s}
}

// shownMetadata is GET METADATA of a key slot that holds a shown key.
func (k *slotKey) shownMetadata() reply {
	data := append(append(tlv(tagAlgorithm, []byte{k.alg}), tlv(tagPolicy, []byte{k.pin, k.touch})...), tlv(tagOrigin, []byte{k.shown.Origin})...)
	if len(k.shown.Public) > 0 {
		data = append(data, tlv(tagPublic, k.shown.Public)...)
	}
	return reply{sw: swOK, data: data}
}
