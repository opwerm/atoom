package usbhid

import (
	"errors"

	"atoom.id/key/usbhid/internal/wire"
)

// ErrGone means that the device is gone: unplugged, or failed for good. A caller drops what it knew of the key and starts again
// with Discover.
var ErrGone = wire.ErrGone

// ErrClosed is returned by a call on a Device that was closed, or never opened.
var ErrClosed = wire.ErrClosed

// ErrInUse is returned when a Device is held already: by a second ctaphid.Open on it, and by Close while a Key holds it (close
// the Key instead).
var ErrInUse = errors.New("usbhid: the device is held by a key")

// ErrNotHIDNode is returned by Candidate.Open for a path that is not a character device with the numbers that sysfs gave: a
// symbolic link, another kind of file, or a node that changed while it was opened. The path was not opened for use.
var ErrNotHIDNode = errors.New("usbhid: not the hidraw node that was found")

// ErrWrongDevice is returned by Candidate.Open when sysfs no longer describes the device that Discover found.
var ErrWrongDevice = errors.New("usbhid: the device is not the one that was found")

// ErrNotSupported is returned on a system that is not Linux on amd64 or arm64.
var ErrNotSupported = errors.New("usbhid: not supported on this system: a hidraw node needs Linux on amd64 or arm64")
