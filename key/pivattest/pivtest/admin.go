package pivtest

// The administration of the card beyond CHANGE REFERENCE DATA and SET MANAGEMENT KEY: RESET RETRY COUNTER, PUT DATA and the vendor's DELETE
// KEY (firmware 5.7).

// maxObject is the most bytes inside the 53 of a data object the card stores: the vendor's library gives a buffer of 3072 bytes, of which
// the tag list and the header of the 53 take 9 (assumed: R48).
const maxObject = 3072 - 9

// resetRetry is RESET RETRY COUNTER: 00 2C 00 80, the PUK and the new PIN, 8 bytes each. A right PUK sets the PIN, brings both counters
// back to their maximum and leaves "PIN verified" as it was; a wrong one spends a try of the PUK (assumed: R47). It needs no blocked PIN.
func (c *state) resetRetry(cmd *command) reply {
	if cmd.p1 != 0 {
		return status(swWrongP1P2) // assumed: R47
	}
	if cmd.p2 != refPIN {
		return status(swRefNotFound) // assumed: R47
	}
	if len(cmd.data) != 16 {
		return status(swWrongLength) // assumed: R47
	}
	next := unpad(cmd.data[8:])
	if !validValue(next) {
		return status(swWrongData) // assumed: R47
	}
	if c.puk.left == 0 {
		return status(swBlocked)
	}
	if !c.puk.matches(cmd.data[:8]) {
		c.verified = false
		return status(c.puk.wrong())
	}
	c.pin.value = append([]byte(nil), next...)
	c.pin.isDefault = false
	c.pin.left, c.puk.left = c.pin.max, c.puk.max // the PUK's counter: assumed: R47, and measured on 5.8.0
	return status(swOK)
}

// putData is PUT DATA: 00 DB 3F FF, 5C 03 <id> and 53 L <the bytes>. It needs the management key authenticated in this session. The object
// is kept as it came, with its 53; an empty 53 removes it (assumed: R48).
func (c *state) putData(cmd *command) reply {
	if cmd.p1 != 0x3F || cmd.p2 != 0xFF {
		return status(swWrongP1P2) // assumed: R48
	}
	if !c.authed {
		return status(swSecurity)
	}
	d := cmd.data
	if len(d) < 7 || d[0] != 0x5C || d[1] != 0x03 {
		return status(swWrongData) // assumed: R48
	}
	id := uint32(d[2])<<16 | uint32(d[3])<<8 | uint32(d[4])
	tag, value, rest, ok := readTLV(d[5:])
	if !ok || tag != tagObject || len(rest) != 0 {
		return status(swWrongData) // assumed: R48
	}
	if len(value) > maxObject {
		return status(swNoSpace) // assumed: R48
	}
	if len(value) == 0 {
		delete(c.objects, id)
		return status(swOK)
	}
	c.objects[id] = append([]byte(nil), d[5:]...)
	return status(swOK)
}

// deleteKey is the vendor's DELETE KEY: 00 F6 FF <slot>, the form of MOVE KEY with no target. It needs firmware 5.7 and the management key
// authenticated in this session. Moving a key is not part of this card. A slot with no key is 6A88 (assumed: R49).
func (c *state) deleteKey(cmd *command) reply {
	if c.fw[0] < 5 || (c.fw[0] == 5 && c.fw[1] < 7) {
		return status(swInsNotAllowed) // assumed: R49
	}
	if cmd.p1 != 0xFF || slotObject(cmd.p2) == 0 {
		return status(swWrongP1P2) // assumed: R49
	}
	if len(cmd.data) != 0 {
		return status(swWrongLength) // assumed: R49
	}
	if !c.authed {
		return status(swSecurity)
	}
	if _, found := c.slots[cmd.p2]; !found {
		return status(swRefNotFound) // assumed: R49
	}
	delete(c.slots, cmd.p2)
	return status(swOK)
}
