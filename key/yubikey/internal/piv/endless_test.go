package piv

import (
	"errors"
	"testing"
	"time"
)

// endless says after every command that more of the answer waits, and gives body octets each time.
type endless struct{ body, calls int }

func (e *endless) Transmit([]byte, time.Duration) ([]byte, error) {
	e.calls++
	return append(make([]byte, e.body), 0x61, 0x00), nil
}

// An answer that does not end costs a bounded number of exchanges: two when GET RESPONSE brings nothing, and maxGetResponse more than
// the command when it drips.
func TestAnAnswerThatDoesNotEnd(t *testing.T) {
	for body, want := range map[int]int{0: 2, 1: 1 + maxGetResponse} {
		e := &endless{body: body}
		if err := New(e).Select(time.Second); !errors.Is(err, ErrMalformed) || e.calls != want {
			t.Errorf("%d octets an answer: %v after %d exchanges", body, err, e.calls)
		}
		e = &endless{body: body}
		var ue *UncertainError
		if err := New(e).DeleteKey(0x9A, time.Second); !errors.As(err, &ue) || e.calls != want {
			t.Errorf("%d octets an answer to a change: %v after %d exchanges", body, err, e.calls)
		}
	}
}

// maxGetResponse answers are still read: the limit is not below what it says.
func TestTheLongestAnswerThatIsRead(t *testing.T) {
	s := scripted{}
	for range maxGetResponse {
		s = append(s, []byte{1, 0x61, 0x00})
	}
	s = append(s, []byte{1, 0x90, 0x00})
	out, err := New(&s).Attest(0x9A, time.Second)
	if err != nil || len(out) != maxGetResponse+1 {
		t.Errorf("%d octets, %v", len(out), err)
	}
}
