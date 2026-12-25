package pivtest

import "bytes"

// What a test reads of the card after the code under test has run. None of these is a command: they spend no try, verify nothing and
// are not in the Log. None gives a value of the card out: a test says a value and hears whether it is the card's.

// PINTries is the tries of the PIN: how many are left and how many there are.
func (card *Card) PINTries() (left, most int) { return card.tries(refPIN) }

// PUKTries is the tries of the PUK: how many are left and how many there are.
func (card *Card) PUKTries() (left, most int) { return card.tries(refPUK) }

func (card *Card) tries(ref byte) (int, int) {
	c := card.st()
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.ref(ref)
	return int(r.left), int(r.max)
}

// PINIs says whether v is the PIN of the card.
func (card *Card) PINIs(v []byte) bool { return card.is(refPIN, v) }

// PUKIs says whether v is the PUK of the card.
func (card *Card) PUKIs(v []byte) bool { return card.is(refPUK, v) }

func (card *Card) is(ref byte, v []byte) bool {
	c := card.st()
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Equal(c.ref(ref).value, v)
}

// ManagementKeyIs says whether key is the management key of the card.
func (card *Card) ManagementKeyIs(key []byte) bool {
	c := card.st()
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Equal(c.mgmt.value, key)
}

// ForgetTouches takes back the answers that Touch and NoTouch said and no wait has taken: the next wait gets none.
func (card *Card) ForgetTouches() {
	c := card.st()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.touches = nil
}
