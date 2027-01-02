package piv

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

// scripted answers each command with the next of its answers.
type scripted [][]byte

func (s *scripted) Transmit([]byte, time.Duration) ([]byte, error) {
	if len(*s) == 0 {
		return nil, errors.New("no more answers")
	}
	r := (*s)[0]
	*s = (*s)[1:]
	return r, nil
}

// broken is a card that begins an answer and breaks it off with sw.
func broken(sw uint16) *Card { return New(&scripted{{0x01, 0x61, 0x10}, word(sw)}) }

func word(sw uint16) []byte { return binary.BigEndian.AppendUint16(nil, sw) }

// A word that breaks off an answer which the card had begun is not "no key", "no certificate" or a count of tries.
func TestAWordAfterABegunAnswerSaysNothing(t *testing.T) {
	for _, sw := range []uint16{SWNotFound, SWNoReference} {
		if _, err := New(&scripted{word(sw)}).Facts(0x9A, time.Second); !errors.Is(err, ErrNoKey) {
			t.Errorf("Facts %04X: %v", sw, err)
		}
		if _, err := New(&scripted{word(sw)}).SlotMetadata(0x9A, time.Second); !errors.Is(err, ErrNoKey) {
			t.Errorf("SlotMetadata %04X: %v", sw, err)
		}
		if _, err := broken(sw).Facts(0x9A, time.Second); errors.Is(err, ErrNoKey) || Refused(err, sw) || SW(err) != sw {
			t.Errorf("Facts after a begun answer, %04X: %v", sw, err)
		}
		if _, err := broken(sw).SlotMetadata(0x9A, time.Second); errors.Is(err, ErrNoKey) || SW(err) != sw {
			t.Errorf("SlotMetadata after a begun answer, %04X: %v", sw, err)
		}
	}
	if _, err := New(&scripted{word(SWNotFound)}).SlotCertificate(0x9A, time.Second); !errors.Is(err, ErrNoCertificate) {
		t.Errorf("SlotCertificate: %v", err)
	}
	if _, err := broken(SWNotFound).SlotCertificate(0x9A, time.Second); errors.Is(err, ErrNoCertificate) || SW(err) != SWNotFound {
		t.Errorf("SlotCertificate after a begun answer: %v", err)
	}
	for _, sw := range []uint16{0x63C2, SWBlocked} {
		if n, verified, err := broken(sw).PINStatus(time.Second); err == nil || n != 0 || verified {
			t.Errorf("PINStatus after a begun answer, %04X: %d %t %v", sw, n, verified, err)
		}
	}
}
