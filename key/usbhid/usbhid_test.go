package usbhid

import (
	"errors"
	"reflect"
	"testing"

	"atoom.id/key/usbhid/internal/wire"
)

func TestFIDODescriptor(t *testing.T) {
	cases := []struct {
		name string
		b    []byte
		want bool
	}{
		{"fido", []byte{0x06, 0xD0, 0xF1, 0x09, 0x01, 0xA1, 0x01, 0xC0}, true},
		{"empty", nil, false},
		{"keyboard", []byte{0x05, 0x01, 0x09, 0x06, 0xA1, 0x01, 0xC0}, false},
		{"page with no collection", []byte{0x06, 0xD0, 0xF1}, false},
		{"page only inside another collection", []byte{0x05, 0x01, 0xA1, 0x01, 0x06, 0xD0, 0xF1, 0xA1, 0x02, 0xC0, 0xC0}, false},
		{"report ids", []byte{0x06, 0xD0, 0xF1, 0xA1, 0x01, 0x85, 0x01, 0xC0}, false},
		{"cut item", []byte{0x06, 0xD0}, false},
		{"cut long item", []byte{0xFE, 0x05}, false},
		{"long item past the end", []byte{0xFE, 0x05, 0x00, 0x01}, false},
		{"long item skipped", []byte{0xFE, 0x01, 0x00, 0x06, 0x06, 0xD0, 0xF1, 0xA1, 0x01, 0xC0}, true},
		{"collection left open", []byte{0x06, 0xD0, 0xF1, 0xA1, 0x01}, false},
		{"end without a collection", []byte{0xC0}, false},
	}
	for _, c := range cases {
		if got := fidoDescriptor(c.b); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func FuzzFIDODescriptor(f *testing.F) {
	f.Add([]byte{0x06, 0xD0, 0xF1, 0x09, 0x01, 0xA1, 0x01, 0xC0})
	f.Add([]byte{0xFE, 0xFF, 0x00})
	f.Add([]byte{0x07, 0x01})
	f.Fuzz(func(_ *testing.T, b []byte) { fidoDescriptor(b) })
}

// A Device has no method that sends or reads a frame.
func TestDeviceOnlyCloses(t *testing.T) {
	typ := reflect.TypeFor[*Device]()
	if typ.NumMethod() != 1 || typ.Method(0).Name != "Close" {
		t.Errorf("a Device has %d exported methods, and only Close is expected", typ.NumMethod())
	}
}

func TestDevicesThatCannotBeTaken(t *testing.T) {
	var zero Device
	if _, _, err := wire.Take(&zero); !errors.Is(err, ErrClosed) {
		t.Errorf("the zero Device: %v", err)
	}
	if err := zero.Close(); err != nil {
		t.Errorf("close of the zero Device: %v", err)
	}
	if _, _, err := wire.Take((*Device)(nil)); !errors.Is(err, ErrClosed) {
		t.Errorf("nil: %v", err)
	}
}
