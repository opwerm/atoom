package usbhidtest

import (
	"testing"
	"time"

	"atoom.id/key/usbhid/internal/wire"
)

// A key whose keepalives are behind a clock that another key moved on does not take the clock back.
func TestSharedClockGoesForwardOnly(t *testing.T) {
	clock := NewClock()
	k := NewKey(clock, Spec{})
	k.Device()
	l := &link{k}
	var selection [wire.FrameSize]byte
	copy(selection[:], []byte{1, 2, 3, 4, hidCBOR | 0x80, 0, 1, 0x0B})
	if err := l.WriteFrame(&selection, 0); err != nil {
		t.Fatal(err)
	}
	clock.Advance(5 * time.Second) // as another key on the clock does
	later := clock.Now()
	buf := make([]byte, wire.FrameSize+1)
	if _, err := l.ReadFrame(buf, 0); err != nil {
		t.Fatal(err)
	}
	if clock.Now().Before(later) {
		t.Errorf("the clock went back by %v", later.Sub(clock.Now()))
	}
}
