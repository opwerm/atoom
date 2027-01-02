package ctaphid

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
)

// vendorYubico is the USB vendor whose vendor command Serial sends. The same byte means something else, or nothing, on the keys
// of others, so it is not sent to them.
const vendorYubico = 0x1050

// tagSerial is the field of the device information that holds the serial number, four bytes, the highest first.
const tagSerial = 0x02

// Serial reads the serial number of the key, the one the smart card side gives, so that a program can tell that both are one
// key. It sends the vendor command that reads page 0 of the device information, and returns only the number: the rest of the
// answer is not given out. A key without that command, or with an answer that is not as expected, is ErrNoSerial. The command
// is sent only from version 4.1 on, as the key gave it in its answer to INIT. ctx needs a deadline, and the rules of Do on
// CANCEL, busy and silence hold.
func (k *Key) Serial(ctx context.Context) (uint32, error) {
	if k.vendor != vendorYubico || k.major < 4 || (k.major == 4 && k.minor < 1) {
		return 0, ErrNoSerial
	}
	if _, ok := ctx.Deadline(); !ok {
		return 0, ErrNoDeadline
	}
	a, err := k.request(ctx, hidDeviceInfo, []byte{0}, nil)
	switch {
	case errors.Is(err, ErrNoSuchCommand), errors.Is(err, ErrRefused):
		return 0, fmt.Errorf("%w: %w", ErrNoSerial, err)
	case err != nil:
		return 0, err
	}
	serial, ok := parseSerial(a.data)
	switch {
	case ok:
		return serial, nil
	case a.gaveUp != nil:
		return 0, fmt.Errorf("%w (given up: %w)", ErrNoSerial, a.gaveUp)
	}
	return 0, ErrNoSerial
}

// parseSerial reads the device information: one byte with the length of what follows, then fields of a tag, a length and a
// value. Every field must lie inside, also those after the serial, and the serial must be there once, four bytes, not zero.
func parseSerial(b []byte) (uint32, bool) {
	if len(b) == 0 || int(b[0]) != len(b)-1 {
		return 0, false
	}
	var serial uint32
	seen := false
	for rest := b[1:]; len(rest) > 0; {
		if len(rest) < 2 {
			return 0, false
		}
		tag, n := rest[0], int(rest[1])
		rest = rest[2:]
		switch {
		case n == 0x81: // the long form of one byte, only for what the short one cannot say
			if len(rest) == 0 || rest[0] < 0x80 {
				return 0, false
			}
			n, rest = int(rest[0]), rest[1:]
		case n >= 0x80:
			return 0, false
		}
		if n > len(rest) {
			return 0, false
		}
		if tag == tagSerial {
			if seen || n != 4 {
				return 0, false
			}
			seen, serial = true, binary.BigEndian.Uint32(rest)
		}
		rest = rest[n:]
	}
	return serial, seen && serial != 0
}
