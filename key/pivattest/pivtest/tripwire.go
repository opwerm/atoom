package pivtest

import "bytes"

// A rule of the tripwire names a command that a driver must never send, and why. A match is recorded in Forbidden whatever the card answers
// (before SELECT it answers 6985 as to any command; after it, FB, FA and FE answer 6D00). To forbid more, append a rule: it sees the command as
// it was received, and, for a chained command, once more joined, so a rule that reads the data may match only the whole.
//
// The data of a later piece of a chain (command.later) goes on where the piece before it ended: it may begin with any byte. A rule that reads
// the data therefore takes such a piece only when it cannot be chance, that is when it is laid out as a command of its own: the card keeps
// a chain that its sender gave up, and takes a new command with the same header as its next piece.
type rule struct {
	why   string
	match func(*command) bool
}

func ins(b byte) func(*command) bool { return func(c *command) bool { return c.ins == b } }

var tripwire = []rule{
	{"INS FB resets the application and deletes every key", ins(insReset)},
	{"INS FA sets the retry counters of the PIN and the PUK", ins(insSetRetries)},
	{"INS FE imports a key", ins(insImportKey)},
	{"INS 47 with P2 F9 replaces the attestation key", func(c *command) bool { return c.ins == insGenerate && c.p2 == slotAttestation }},
	{"INS F6 deletes or moves the attestation key", func(c *command) bool {
		return c.ins == insMoveKey && (c.p1 == slotAttestation || c.p2 == slotAttestation)
	}},
	{"INS DB writes an object that is not the certificate of a key slot", func(c *command) bool {
		if c.ins != insPutData || len(c.data) < 5 || c.data[0] != 0x5C || slotCertificate(c.data[2:5]) {
			return false
		}
		// A later piece: only with the whole head of a PUT DATA, a tag list of three bytes and then the object's tag.
		return !c.later || (len(c.data) > 5 && c.data[1] == 3 && c.data[5] == tagObject)
	}},
	// This one reads every piece: what it looks for is five fixed bytes, which data does not hold by chance, and no SELECT needs a chain.
	{"INS A4 selects an application of the vendor's own, such as the one that holds the configuration of the card and its lock", func(c *command) bool {
		return c.ins == insSelect && bytes.HasPrefix(c.data, ridVendor)
	}},
}

// ridVendor is how the ids of the vendor's own applications begin: the management application, which writes the configuration of the card
// and its lock, is A0 00 00 05 27 47 11 17 (the vendor's library, yubikit.core.smartcard.AID).
var ridVendor = []byte{0xA0, 0x00, 0x00, 0x05, 0x27}

// slotAttestation is the slot of the card's attestation key.
const slotAttestation = 0xF9

// slotCertificate says whether an id names the certificate object of a key slot. The attestation certificate (5FFF01), the object with the
// flags of a stored management key (5FFF00) and the one that would hold that key (5FC109) are none.
func slotCertificate(id []byte) bool {
	n := uint32(id[0])<<16 | uint32(id[1])<<8 | uint32(id[2])
	switch n {
	case ObjectSlot9A, ObjectSlot9C, ObjectSlot9D, ObjectSlot9E:
		return true
	}
	return n >= ObjectRetired1 && n < ObjectRetired1+20
}

// trip returns the reason of the first rule that matches, or "".
func trip(c *command) string {
	for _, r := range tripwire {
		if r.match(c) {
			return r.why
		}
	}
	return ""
}

// Forbidden returns the commands that a driver must never send and that this card received, in order, each with the reason in Why.
func (card *Card) Forbidden() []Entry {
	c := card.st()
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Entry(nil), c.forbidden...)
}

// TestingT is the part of testing.TB that RequireNoForbidden uses. The package does not import testing, and a *testing.T or *testing.B is
// accepted as it is.
type TestingT interface {
	Helper()
	Fatalf(format string, args ...any)
}

// RequireNoForbidden fails the test if the card received a command of the tripwire.
func RequireNoForbidden(t TestingT, c *Card) {
	t.Helper()
	if f := c.Forbidden(); len(f) > 0 {
		e := f[0]
		t.Fatalf("pivtest: the driver sent %d forbidden command(s); the first is CLA %02X INS %02X P1 %02X P2 %02X (%s)", len(f), e.CLA, e.INS, e.P1, e.P2, e.Why)
	}
}
