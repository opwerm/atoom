package pivtest

import (
	"bytes"
	"fmt"
)

// A reference is the PIN or the PUK: a value of 6 to 8 bytes, a counter of the tries left and its maximum, and whether the value is the
// factory one. On the wire a value is padded with FF to 8 bytes.
type reference struct {
	value     []byte
	factory   string
	isDefault bool // value is factory: set it with setValue (R23)
	left, max byte
}

// setValue keeps a copy of v, and says whether it is the factory value: a card of firmware 5.8.0 answers from the value and not from
// whether it was ever changed (measured; for other firmware assumed: R23).
func (r *reference) setValue(v []byte) {
	r.value = append([]byte(nil), v...)
	r.isDefault = string(r.value) == r.factory
}

func newReference(name, given, factory string, most byte) reference {
	if most == 0 {
		most = 3
	}
	r := reference{factory: factory, left: most, max: most}
	r.setValue([]byte(factory))
	if given != "" {
		if !validValue([]byte(given)) {
			panic("pivtest: the " + name + " must be 6 to 8 bytes")
		}
		if given[len(given)-1] == 0xFF {
			panic("pivtest: the " + name + " must not end in the byte FF, which is the padding of a value on the wire: it could never be sent")
		}
		r.setValue([]byte(given))
	}
	return r
}

func validValue(v []byte) bool { return len(v) >= 6 && len(v) <= 8 }

// unpad removes the FF padding: the byte FF and no other. (bytes.TrimRight reads its cutset as UTF-8, where "\xff" is no character, and
// trims every byte at the end that is no valid UTF-8.)
func unpad(b []byte) []byte {
	n := len(b)
	for n > 0 && b[n-1] == 0xFF {
		n--
	}
	return b[:n]
}

// matches compares a block of 8 bytes with the value, as the card does: padded to 8 bytes.
func (r *reference) matches(block []byte) bool {
	return len(block) == 8 && bytes.Equal(unpad(block), r.value)
}

// Format prints the counters and the flag, and not the value, for every verb.
func (r reference) Format(f fmt.State, _ rune) {
	_, _ = f.Write(fmt.Appendf(nil, "reference{value not shown, default %t, tries %d of %d}", r.isDefault, r.left, r.max))
}

// wrong spends one try and gives the status word of the counter.
func (r *reference) wrong() uint16 {
	if r.left > 0 {
		r.left--
	}
	return r.counter()
}

// counter is 63Cx. The four bits of x count to 15: with more tries left the word is 63CF, "15 or more" (assumed: the driver reads it
// so). GET METADATA states the number itself.
func (r *reference) counter() uint16 { return swTriesLeft | uint16(min(r.left, 15)) }

func (c *state) ref(p2 byte) *reference {
	switch p2 {
	case refPIN:
		return &c.pin
	case refPUK:
		return &c.puk
	}
	return nil
}

// verify is VERIFY of the PIN: P2 80 and eight bytes. With no data it reads the counter and spends no try: 63Cx when the PIN is not
// verified, 9000 when it is (measured on two cards, research page "PIN, touch, delete, move and reset"). A wrong value spends a try and
// leaves the PIN not verified (assumed: R20).
//
// With P1 FF and no data it resets the security status of the reference, as SP 800-73-4 defines it: "PIN verified" becomes false, no try is
// spent and the answer is 9000. For a blocked PIN it is also 9000: the standard does not say, and the command spends and reveals nothing
// (assumed: R8). With data present it is 6700 (assumed: R8).
func (c *state) verify(cmd *command) reply {
	if cmd.p1 != 0 && cmd.p1 != 0xFF {
		return status(swWrongP1P2) // assumed: R8
	}
	if cmd.p2 != refPIN {
		return status(swRefNotFound) // assumed: R8
	}
	if cmd.p1 == 0xFF {
		if len(cmd.data) != 0 {
			return status(swWrongLength) // assumed: R8
		}
		c.verified = false
		return status(swOK)
	}
	switch len(cmd.data) {
	case 0:
		if c.verified {
			return status(swOK)
		}
		return status(c.pin.counter())
	case 8:
	default:
		return status(swWrongLength) // assumed: R8
	}
	if c.pin.left == 0 {
		c.verified = false
		return status(swBlocked)
	}
	// A block whose value, with the padding taken off, is shorter than 6 bytes (all FF, or "1234" and four FF) can match no PIN: it is a wrong
	// value like any other and spends a try, where a card might refuse it with 6A80 and spend none (assumed: R8).
	if !c.pin.matches(cmd.data) {
		c.verified = false // assumed: R20
		return status(c.pin.wrong())
	}
	c.pin.left = c.pin.max
	c.verified = true
	c.justPIN = true // what the next command takes when its key's PIN policy is "always" (assumed: R41)
	return status(swOK)
}

// changeReference is CHANGE REFERENCE DATA: P2 80 for the PIN or 81 for the PUK, the old value and the new one, 8 bytes each. A wrong old
// value spends a try of that reference's own counter. A new value of fewer than 6 or more than 8 bytes is refused before any try is
// spent (assumed: R8).
func (c *state) changeReference(cmd *command) reply {
	if cmd.p1 != 0 {
		return status(swWrongP1P2) // assumed: R8
	}
	r := c.ref(cmd.p2)
	if r == nil {
		return status(swRefNotFound) // assumed: R8
	}
	if len(cmd.data) != 16 {
		return status(swWrongLength) // assumed: R8
	}
	next := unpad(cmd.data[8:])
	if !validValue(next) {
		return status(swWrongData) // assumed: R8
	}
	if r.left == 0 {
		return status(swBlocked)
	}
	if !r.matches(cmd.data[:8]) {
		if r == &c.pin {
			c.verified = false // assumed: R20
		}
		return status(r.wrong())
	}
	r.setValue(next)
	r.left = r.max
	return status(swOK)
}
