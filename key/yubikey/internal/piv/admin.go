package piv

import (
	"bytes"
	"errors"
	"fmt"
	"time"
)

// The commands of the administration of the card (record 0066). Each has the shape of the vendor's page or of SP 800-73-4, which
// key/yubikey/docs/card-service.md cites. What a function cannot say, no caller can send: a slot is a key slot and never f9, an object is
// the certificate object of a key slot, and a management key is AES-192 with a touch.

// The references of the PIN, the PUK and the management key.
const (
	RefPIN           byte = 0x80
	RefPUK           byte = 0x81
	RefManagementKey byte = refManagement
)

// ManagementKeyLen is the length of an AES-192 management key.
const ManagementKeyLen = 24

// MaxCertificate is the most octets of a certificate that fit the object of a slot: the vendor's library gives a command buffer of 3072
// octets, of which the ids and the lengths of PUT DATA take 9 and the wrapping of a certificate takes 9.
const MaxCertificate = 3072 - 9 - 9

// ErrSlot is a reference that is no key slot.
var ErrSlot = errors.New("piv: not a key slot")

// KeySlots are the slots that hold a key pair of a user, in the order the vendor lists them. The attestation slot f9 is none.
func KeySlots() []byte {
	out := []byte{0x9A, 0x9C, 0x9D, 0x9E}
	for s := byte(0x82); s <= 0x95; s++ {
		out = append(out, s)
	}
	return out
}

// UncertainError is a command that changes the card and of which nobody knows whether it was carried out: it was given to the reader, and
// no answer came, or one that does not say. It holds no octet of the command.
type UncertainError struct {
	Command string
	err     error
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("piv: %s was sent and may have been carried out: %v", e.Command, e.err)
}

func (e *UncertainError) Unwrap() error { return e.err }

// refusal says that a status word means "not carried out". Any other word but 9000, such as 6581 (memory failure) or 6F00, leaves it open.
func refusal(sw uint16) bool {
	if sw&swTriesLeftMask == swTriesLeft {
		return true
	}
	switch sw {
	case SWSecurity, SWBlocked, 0x6984, SWConditions, 0x6986, 0x6700, SWWrongData, 0x6A81, SWNotFound, SWNoSpace, 0x6A86, SWNoReference, 0x6B00,
		SWUnknownINS, 0x6E00:
		return true
	}
	return false
}

// change sends a command that changes the card, once. A status word that refuses it is a *StatusError: the card is as it was, but for a
// counter of tries. Everything else that is not 9000 is an *UncertainError, and so is every failure after the card began its answer
// with 61xx.
func (c *Card) change(ins, p1, p2 byte, data []byte, le bool, budget time.Duration) ([]byte, error) {
	out, given, err := c.send(ins, p1, p2, data, le, budget)
	var se *StatusError
	if errors.As(err, &se) && se.more {
		// Not wrapped: no caller may read this word as the card's answer to the command (a count of tries, "unknown command", "no room").
		return nil, &UncertainError{Command: se.Command, err: fmt.Errorf("the answer broke off with %04X", se.SW)}
	}
	if err == nil || !given || refusal(SW(err)) {
		return out, err
	}
	return nil, &UncertainError{Command: commandName(ins, p1, p2, nil), err: err}
}

// Facts is what GET METADATA states of a reference: the PIN, the PUK, the management key or the key of a slot. A field that the card does
// not give, or gives in another shape than the vendor's page says, is nil: SlotMetadata and ManagementKey refuse such an answer, and a
// description of the card passes it on.
type Facts struct {
	Algorithm, PIN, Touch, Origin *byte
	Default                       *bool
	Total, Left                   *int
	Point                         []byte // the public key of an elliptic curve
	NoKeyWord                     uint16 // with ErrNoKey: the word that the card said it with, 6A88 or 6A82
	Public                        []byte // what is inside the tag of the public key (04), as the card sent it; nil when it sent none
}

// Facts is GET METADATA. It sends no secret, spends no try and changes nothing. A key slot with no key is ErrNoKey.
func (c *Card) Facts(ref byte, budget time.Duration) (Facts, error) {
	b, err := c.do(0xF7, 0x00, ref, nil, budget)
	if keySlot(ref) && (Refused(err, SWNotFound) || Refused(err, SWNoReference)) {
		return Facts{NoKeyWord: SW(err)}, ErrNoKey
	}
	if err != nil {
		return Facts{}, err
	}
	tags, err := readAll(b)
	if err != nil {
		return Facts{}, err
	}
	var f Facts
	if v := tags[0x01]; len(v) == 1 {
		f.Algorithm = &v[0]
	}
	if v := tags[0x02]; len(v) == 2 {
		f.PIN, f.Touch = &v[0], &v[1]
	}
	if v := tags[0x03]; len(v) == 1 {
		f.Origin = &v[0]
	}
	if v := tags[0x04]; len(v) > 0 {
		f.Public = v
		if inner, err := readAll(v); err == nil {
			f.Point = inner[0x86]
		}
	}
	if v := tags[0x05]; len(v) == 1 && v[0] <= 1 {
		d := v[0] == 1
		f.Default = &d
	}
	if v := tags[0x06]; len(v) == 2 {
		total, left := int(v[0]), int(v[1])
		f.Total, f.Left = &total, &left
	}
	return f, nil
}

// pair is two values of 6 to 8 octets, each padded with FF to 8. The caller clears it.
func pair(a, b []byte) ([]byte, error) {
	if len(a) < 6 || len(a) > 8 || len(b) < 6 || len(b) > 8 {
		return nil, errors.New("piv: a PIN and a PUK are 6 to 8 bytes")
	}
	block := bytes.Repeat([]byte{0xFF}, 16)
	copy(block, a)
	copy(block[8:], b)
	return block, nil
}

// reference sends one of the two commands that take an old and a new value. A wrong old value, or a blocked one, is a *PINError.
func (c *Card) reference(ins, ref byte, old, next []byte, budget time.Duration) error {
	block, err := pair(old, next)
	if err != nil {
		return err
	}
	defer clear(block)
	_, err = c.change(ins, 0x00, ref, block, false, budget)
	switch sw := SW(err); {
	case sw&swTriesLeftMask == swTriesLeft:
		return &PINError{Retries: int(sw & 0x0F)}
	case sw == SWBlocked:
		return &PINError{Retries: 0, NotCompared: true}
	}
	return err
}

// ChangeReference is CHANGE REFERENCE DATA of the PIN or the PUK: the old value, then the new one. It is sent once.
func (c *Card) ChangeReference(ref byte, old, next []byte, budget time.Duration) error {
	if ref != RefPIN && ref != RefPUK {
		return errors.New("piv: neither the PIN nor the PUK")
	}
	return c.reference(0x24, ref, old, next, budget)
}

// ResetRetry is RESET RETRY COUNTER: the PUK, then the new PIN. It is sent once. A *PINError counts the tries of the PUK.
func (c *Card) ResetRetry(puk, pin []byte, budget time.Duration) error {
	return c.reference(0x2C, RefPIN, puk, pin, budget)
}

// SetManagementKey is SET MANAGEMENT KEY with an AES-192 key that needs a touch for each use (P2 FE). It needs the management key
// authenticated in this session.
func (c *Card) SetManagementKey(key []byte, budget time.Duration) error {
	if len(key) != ManagementKeyLen {
		return errors.New("piv: the management key is 24 bytes")
	}
	data := make([]byte, 0, 3+ManagementKeyLen)
	data = append(data, AlgAES192, refManagement, ManagementKeyLen)
	data = append(data, key...)
	defer clear(data)
	_, err := c.change(0xFF, 0xFF, 0xFE, data, false, budget)
	return err
}

// DeleteKey is DELETE KEY of a key slot (firmware 5.7): MOVE KEY with the target FF. The card would take f9 too; this function does not.
func (c *Card) DeleteKey(slot byte, budget time.Duration) error {
	if !keySlot(slot) {
		return ErrSlot
	}
	_, err := c.change(0xF6, 0xFF, slot, nil, false, budget)
	return err
}

// CertificateObject is the id of the certificate object of a key slot.
func CertificateObject(slot byte) (uint32, error) {
	switch {
	case slot == 0x9A:
		return 0x5FC105, nil
	case slot == 0x9C:
		return 0x5FC10A, nil
	case slot == 0x9D:
		return 0x5FC10B, nil
	case slot == 0x9E:
		return 0x5FC101, nil
	case slot >= 0x82 && slot <= 0x95:
		return 0x5FC10D + uint32(slot-0x82), nil
	}
	return 0, ErrSlot
}

// PutCertificate is PUT DATA of the certificate object of a key slot: 5C 03 <id>, 53 { 70 <the octets>, 71 00, FE }. With no octets it is
// 53 with nothing in it, which removes the object, as the vendor's library does. It needs the management key authenticated.
func (c *Card) PutCertificate(slot byte, certificate []byte, budget time.Duration) error {
	id, err := CertificateObject(slot)
	if err != nil {
		return err
	}
	if len(certificate) > MaxCertificate {
		return errors.New("piv: the certificate does not fit the object")
	}
	object := tlv(0x53)
	if len(certificate) > 0 {
		object = tlv(0x53, tlv(0x70, certificate), tlv(0x71, []byte{0x00}), tlv(0xFE))
	}
	list := []byte{0x5C, 0x03, byte(id >> 16), byte(id >> 8), byte(id)} //nolint:gosec // an object id is three octets
	_, err = c.change(0xDB, 0x3F, 0xFF, append(list, object...), false, budget)
	return err
}

// ErrNoCertificate is a slot with no certificate object, or an empty one.
var ErrNoCertificate = errors.New("piv: the slot has no certificate object")

// SlotCertificate reads the certificate object of a key slot and returns the octets of its tag 70. No object is ErrNoCertificate; one
// that is not of the plain form (compressed, or not the standard's shape) is ErrMalformed.
func (c *Card) SlotCertificate(slot byte, budget time.Duration) ([]byte, error) {
	id, err := CertificateObject(slot)
	if err != nil {
		return nil, err
	}
	b, err := c.object(id, budget)
	if Refused(err, SWNotFound) {
		return nil, ErrNoCertificate
	}
	if err != nil {
		return nil, err
	}
	if len(b) == 0 || (len(b) == 2 && b[0] == 0x53 && b[1] == 0x00) {
		return nil, ErrNoCertificate
	}
	return unwrapCertificate(b)
}
