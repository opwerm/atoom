package pivtest

import (
	"bytes"
	"testing"
)

// Only the byte FF is padding. A value that ends in another byte, also one that is no valid UTF-8, matches itself and nothing else.
func TestOnlyTheByteFFIsPadding(t *testing.T) {
	block := func(v []byte) []byte {
		return append(bytes.Clone(v), bytes.Repeat([]byte{0xFF}, 8-len(v))...)
	}
	for _, last := range []byte{0x00, 0x80, 0xBF, 0xC0, 0xC3, 0xFE} {
		value := []byte{'1', '2', '3', '4', '5', '6', last}
		r := newReference("PIN", string(value), DefaultPIN, 3)
		if !r.matches(block(value)) {
			t.Errorf("a value ending in %02x does not match itself", last)
		}
		for _, other := range [][]byte{value[:6], append(bytes.Clone(value[:6]), last^1), append(bytes.Clone(value), last)} {
			if r.matches(block(other)) {
				t.Errorf("a value ending in %02x matches another value of %d bytes", last, len(other))
			}
		}
		// And a value without that byte is not matched by one with it.
		short := newReference("PIN", "123456", DefaultPIN, 3)
		if short.matches(block(value)) {
			t.Errorf("123456 matches 123456 followed by %02x", last)
		}
	}
}
