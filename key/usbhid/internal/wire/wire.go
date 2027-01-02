// Package wire is the frame layer between a usbhid.Device and the packages of this module that speak over it (ctaphid, and the
// simulated key of usbhidtest). It is internal: nothing outside the module can send a frame, because the frames of a Device are
// reached only through this package.
package wire

import (
	"errors"
	"time"
)

// FrameSize is the length of one HID report of a FIDO device, in both directions.
const FrameSize = 64

// The errors of a Link. ErrGone and ErrClosed are the values usbhid gives out under the same names.
var (
	// ErrTimeout means that no frame came, or none could be sent, in the time of the call.
	ErrTimeout = errors.New("usbhid: timed out")
	// ErrWoken means that Wake ended the wait.
	ErrWoken = errors.New("usbhid: the wait was woken")
	// ErrGone means that the device is gone.
	ErrGone = errors.New("usbhid: the device is gone (unplugged or failed)")
	// ErrClosed means that the device was closed.
	ErrClosed = errors.New("usbhid: the device is closed")
)

// Link moves the frames of one open device. ReadFrame and WriteFrame are called by one goroutine at a time; Wake and Close may be
// called from any.
type Link interface {
	// WriteFrame sends one output report. timeout bounds the wait before the write, not the write itself, which can block.
	WriteFrame(f *[FrameSize]byte, timeout time.Duration) error
	// ReadFrame waits at most timeout for one input report, copies it into p and returns its length. p holds more than
	// FrameSize bytes, so that a report of a wrong length shows as such. It returns ErrTimeout, ErrWoken, ErrGone or ErrClosed,
	// or another error of the device.
	ReadFrame(p []byte, timeout time.Duration) (int, error)
	// Wake ends the ReadFrame that waits, or the next one, with ErrWoken.
	Wake()
	// Close closes the device. It is safe to call twice.
	Close() error
}

// The hooks that package usbhid sets when it is initialised. A value of type any here is a *usbhid.Device.
var (
	// NewDevice makes a Device over a Link, for a device of the given USB vendor id.
	NewDevice func(l Link, vendor uint16) any
	// Take hands the Link of a Device to one owner. A second Take before Release fails.
	Take func(d any) (Link, uint16, error)
	// Release gives the Link back, so that the Device can be closed or taken again.
	Release func(d any)
)
