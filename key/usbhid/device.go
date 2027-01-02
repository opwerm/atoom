package usbhid

import (
	"sync"

	"atoom.id/key/usbhid/internal/wire"
)

// Device is one open FIDO interface. ctaphid.Open takes it; the Key then owns it and closes it. A Device has no method that
// sends or reads a frame. The zero Device was never opened: ctaphid.Open refuses it with ErrClosed.
type Device struct {
	mu     sync.Mutex
	link   wire.Link
	vendor uint16
	taken  bool
	closed bool
}

// Close closes a Device that no Key holds. It is safe to call twice. While a Key holds the Device it returns ErrInUse: close the
// Key, which cancels its open request first.
func (d *Device) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.taken {
		return ErrInUse
	}
	if d.closed || d.link == nil {
		return nil
	}
	d.closed = true
	return d.link.Close()
}

// The hooks of the internal frame layer, which nothing outside the module reaches.
func init() {
	wire.NewDevice = func(l wire.Link, vendor uint16) any { return &Device{link: l, vendor: vendor} }
	wire.Take = func(v any) (wire.Link, uint16, error) {
		d, ok := v.(*Device)
		if !ok || d == nil {
			return nil, 0, ErrClosed
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.closed || d.link == nil {
			return nil, 0, ErrClosed
		}
		if d.taken {
			return nil, 0, ErrInUse
		}
		d.taken = true
		return d.link, d.vendor, nil
	}
	wire.Release = func(v any) {
		if d, ok := v.(*Device); ok && d != nil {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.taken = false
		}
	}
}
