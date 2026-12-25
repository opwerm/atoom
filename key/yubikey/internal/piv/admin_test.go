package piv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

var errGone = errors.New("the transport is gone")

// script is a card that answers 9000 and records what it got, but fails at one APDU: with an error of the transport or a status word.
type script struct {
	at   int // the APDU, from 0; -1 for none
	err  error
	resp []byte
	got  [][]byte // copies
	held [][]byte // the slices as they were given
}

func (s *script) Transmit(cmd []byte, _ time.Duration) ([]byte, error) {
	s.got, s.held = append(s.got, bytes.Clone(cmd)), append(s.held, cmd)
	if len(s.got)-1 == s.at {
		return bytes.Clone(s.resp), s.err
	}
	return []byte{0x90, 0x00}, nil
}

var (
	aPIN = []byte("7391-pin")
	aPUK = []byte("8264-pu")
	aKey = []byte("host-made management key")
)

// The commands of the administration, octet for octet as the vendor's pages and SP 800-73-4 give them (docs/card-service.md).
func TestTheCommandsOfTheAdministration(t *testing.T) {
	cert := bytes.Repeat([]byte{0xAB}, 300)
	object := append([]byte{0x5C, 3, 0x5F, 0xC1, 0x0A, 0x53, 0x82, 0x01, 0x35, 0x70, 0x82, 0x01, 0x2C}, cert...)
	object = append(object, 0x71, 1, 0, 0xFE, 0)
	for _, c := range []struct {
		name string
		call func(*Card) error
		want [][]byte
	}{
		{"CHANGE REFERENCE DATA of the PIN", func(c *Card) error { return c.ChangeReference(RefPIN, aPUK, aPIN, time.Second) },
			[][]byte{append(append([]byte{0, 0x24, 0, 0x80, 16}, append(bytes.Clone(aPUK), 0xFF)...), aPIN...)}},
		{"CHANGE REFERENCE DATA of the PUK", func(c *Card) error { return c.ChangeReference(RefPUK, aPIN, aPUK, time.Second) },
			[][]byte{append(append(append([]byte{0, 0x24, 0, 0x81, 16}, aPIN...), aPUK...), 0xFF)}},
		{"RESET RETRY COUNTER", func(c *Card) error { return c.ResetRetry(aPUK, aPIN, time.Second) },
			[][]byte{append(append([]byte{0, 0x2C, 0, 0x80, 16}, append(bytes.Clone(aPUK), 0xFF)...), aPIN...)}},
		{"SET MANAGEMENT KEY", func(c *Card) error { return c.SetManagementKey(aKey, time.Second) },
			[][]byte{append([]byte{0, 0xFF, 0xFF, 0xFE, 27, 0x0A, 0x9B, 24}, aKey...)}},
		{"DELETE KEY", func(c *Card) error { return c.DeleteKey(0x82, time.Second) }, [][]byte{{0, 0xF6, 0xFF, 0x82}}},
		{"PUT DATA", func(c *Card) error { return c.PutCertificate(0x9C, cert, time.Second) },
			[][]byte{append([]byte{0x10, 0xDB, 0x3F, 0xFF, 255}, object[:255]...), append([]byte{0, 0xDB, 0x3F, 0xFF, byte(len(object) - 255)}, object[255:]...)}}, //nolint:gosec // the object is shorter than two parts
		{"PUT DATA of nothing", func(c *Card) error { return c.PutCertificate(0x95, nil, time.Second) },
			[][]byte{{0, 0xDB, 0x3F, 0xFF, 7, 0x5C, 3, 0x5F, 0xC1, 0x20, 0x53, 0}}},
	} {
		s := &script{at: -1}
		if err := c.call(New(s)); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if len(s.got) != len(c.want) {
			t.Errorf("%s: %d APDUs, want %d", c.name, len(s.got), len(c.want))
			continue
		}
		for i := range c.want {
			if !bytes.Equal(s.got[i], c.want[i]) {
				t.Errorf("%s: APDU %d is not the documented one", c.name, i)
			}
			if !bytes.Equal(s.held[i], make([]byte, len(s.held[i]))) {
				t.Errorf("%s: APDU %d is not cleared", c.name, i)
			}
		}
	}
}

// A change that a status word refuses is that word; one that got no answer, or a word that does not say, is uncertain; and a command in
// parts that broke before its last part was not given.
func TestWhatIsKnownOfAChange(t *testing.T) {
	for _, sw := range []uint16{0x6982, 0x6983, 0x6985, 0x6700, 0x6A80, 0x6A81, 0x6A82, 0x6A84, 0x6A86, 0x6A88, 0x6B00, 0x6D00, 0x6E00} {
		err := New(&script{resp: []byte{byte(sw >> 8), byte(sw & 0xFF)}}).DeleteKey(0x9A, time.Second)
		if ue := (*UncertainError)(nil); errors.As(err, &ue) || SW(err) != sw {
			t.Errorf("%04X: %v", sw, err)
		}
	}
	for _, resp := range [][]byte{nil, {}, {0x90}, {0x65, 0x81}, {0x6F, 0x00}, {0x63, 0x00}, {0x62, 0x00}, {0x64, 0x00}} {
		err := New(&script{resp: resp}).DeleteKey(0x9A, time.Second)
		if ue := (*UncertainError)(nil); !errors.As(err, &ue) || ue.Command != "DELETE KEY in slot 9a" {
			t.Errorf("%x: %v, want uncertain", resp, err)
		}
	}
	for name, call := range map[string]func(*Card) error{
		"GENERATE": func(c *Card) error {
			_, err := c.Generate(0x9A, AlgECCP384, PINAlways, TouchAlways, time.Second)
			return err
		},
		"PIN":      func(c *Card) error { return c.ChangeReference(RefPIN, aPUK, aPIN, time.Second) },
		"PUK":      func(c *Card) error { return c.ResetRetry(aPUK, aPIN, time.Second) },
		"key":      func(c *Card) error { return c.SetManagementKey(aKey, time.Second) },
		"PUT DATA": func(c *Card) error { return c.PutCertificate(0x9C, []byte{1}, time.Second) },
	} {
		err := call(New(&script{err: errGone}))
		if ue := (*UncertainError)(nil); !errors.As(err, &ue) || !errors.Is(err, errGone) {
			t.Errorf("%s: %v, want uncertain", name, err)
		}
	}
	// 9000 with no key in it: a key was made, or was not.
	_, err := New(&script{at: -1}).Generate(0x9A, AlgECCP384, PINAlways, TouchAlways, time.Second)
	if ue := (*UncertainError)(nil); !errors.As(err, &ue) {
		t.Errorf("GENERATE with an empty answer: %v", err)
	}
	for at, uncertain := range []bool{false, false, true} {
		s := &script{at: at, err: errGone}
		err := New(s).PutCertificate(0x9C, make([]byte, 600), time.Second)
		if ue := (*UncertainError)(nil); errors.As(err, &ue) != uncertain || !errors.Is(err, errGone) || len(s.got) != at+1 {
			t.Errorf("part %d: %v after %d APDUs", at, err, len(s.got))
		}
	}
	for left, resp := range [][]byte{{0x63, 0xC0}, {0x63, 0xC1}, {0x63, 0xC2}} {
		err := New(&script{resp: resp}).ChangeReference(RefPUK, aPIN, aPUK, time.Second)
		if pe := (*PINError)(nil); !errors.As(err, &pe) || pe.Retries != left {
			t.Errorf("%X: %v", resp, err)
		}
	}
}

// begins is a card that begins its answer with 61xx and ends it, on GET RESPONSE, with a word.
type begins struct {
	sw    uint16
	calls int
}

func (b *begins) Transmit([]byte, time.Duration) ([]byte, error) {
	if b.calls++; b.calls == 1 {
		return []byte{0x61, 0x10}, nil
	}
	return binary.BigEndian.AppendUint16(nil, b.sw), nil
}

// A card that began its answer to a changing command says nothing of the change with the word that breaks it off: also a word that refuses
// a command, and a count of tries, leave it uncertain, and no caller reads the word as the answer to the command.
func TestAWordAfterTheAnswerBeganIsUncertain(t *testing.T) {
	for _, sw := range []uint16{0x6D00, 0x6985, 0x6700, 0x6A80, 0x6A84, 0x63C2, 0x6983, 0x6F00} {
		for name, call := range map[string]func(*Card) error{
			"GENERATE": func(c *Card) error {
				_, err := c.Generate(0x9C, AlgECCP384, PINAlways, TouchAlways, time.Second)
				return err
			},
			"DELETE KEY":            func(c *Card) error { return c.DeleteKey(0x9C, time.Second) },
			"CHANGE REFERENCE DATA": func(c *Card) error { return c.ChangeReference(RefPIN, aPUK, aPIN, time.Second) },
			"PUT DATA":              func(c *Card) error { return c.PutCertificate(0x9C, []byte{1}, time.Second) },
		} {
			err := call(New(&begins{sw: sw}))
			var ue *UncertainError
			var pe *PINError
			if !errors.As(err, &ue) || errors.As(err, &pe) || SW(err) != 0 {
				t.Errorf("%s, %04X: %v, want uncertain", name, sw, err)
			}
		}
	}
}

// What the package will not send: a write to the attestation slot or to a reference that is no key slot, a management key that is not
// AES-192, a PIN or a PUK of another length, and an object that does not fit.
func TestWhatIsNotSentAtAll(t *testing.T) {
	s := &script{at: -1}
	c := New(s)
	for ref := range 256 {
		slot := byte(ref)
		if bytes.IndexByte(KeySlots(), slot) >= 0 {
			continue
		}
		_, gen := c.Generate(slot, AlgECCP384, PINAlways, TouchAlways, time.Second)
		_, read := c.SlotCertificate(slot, time.Second)
		for what, err := range map[string]error{"GENERATE": gen, "DELETE KEY": c.DeleteKey(slot, time.Second), "PUT DATA": c.PutCertificate(slot, []byte{1}, time.Second), "GET DATA": read} {
			if !errors.Is(err, ErrSlot) {
				t.Errorf("%s of %02x: %v", what, slot, err)
			}
		}
	}
	for _, n := range []int{0, 16, 23, 25, 32} {
		if c.SetManagementKey(make([]byte, n), time.Second) == nil {
			t.Errorf("a management key of %d octets", n)
		}
	}
	for _, ref := range []byte{0x00, 0x82, 0x9B} {
		if c.ChangeReference(ref, aPIN, aPUK, time.Second) == nil {
			t.Errorf("CHANGE REFERENCE DATA of %02x", ref)
		}
	}
	for _, v := range [][]byte{nil, []byte("12345"), []byte("123456789")} {
		if c.ChangeReference(RefPIN, v, aPIN, time.Second) == nil || c.ChangeReference(RefPIN, aPIN, v, time.Second) == nil || c.ResetRetry(aPUK, v, time.Second) == nil {
			t.Errorf("a value of %d octets", len(v))
		}
	}
	if c.PutCertificate(0x9A, make([]byte, MaxCertificate+1), time.Second) == nil {
		t.Error("an object that does not fit")
	}
	if len(s.got) != 0 {
		t.Errorf("%d APDUs were sent", len(s.got))
	}
}

// The buffers of the commands that carry a secret are cleared once they are given to the reader, also when the reader fails.
func TestACommandBufferWithASecretIsCleared(t *testing.T) {
	secret := []byte("12345678")
	key := []byte("a management key of 24..")
	for name, call := range map[string]func(c *Card) error{
		"VERIFY":                func(c *Card) error { return c.Verify(secret, time.Second) },
		"CHANGE REFERENCE DATA": func(c *Card) error { return c.ChangeReference(RefPUK, secret, secret, time.Second) },
		"RESET RETRY COUNTER":   func(c *Card) error { return c.ResetRetry(secret, secret, time.Second) },
		"SET MANAGEMENT KEY":    func(c *Card) error { return c.SetManagementKey(key, time.Second) },
	} {
		for _, fails := range []error{nil, errors.New("the reader failed")} {
			h := &holding{err: fails}
			_ = call(New(h))
			if len(h.held) == 0 || !bytes.Equal(h.held, make([]byte, len(h.held))) || h.spare != 0 {
				t.Errorf("%s, %v: the buffer is %d octets, not cleared or grown", name, fails, len(h.held))
			}
			if !bytes.Equal(secret, []byte("12345678")) || !bytes.Equal(key, []byte("a management key of 24..")) {
				t.Errorf("%s: the caller's slice was written", name)
			}
		}
	}
}

// holding keeps the slice it was given, not a copy.
type holding struct {
	held  []byte
	spare int
	err   error
}

func (h *holding) Transmit(apdu []byte, _ time.Duration) ([]byte, error) {
	h.held, h.spare = apdu, max(0, cap(apdu)-len(apdu)-1) // the one spare octet is that of Le
	return []byte{0x90, 0x00}, h.err
}
