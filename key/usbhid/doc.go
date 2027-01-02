// Package usbhid is the USB layer under the passkey side of a security key: it finds the devices that have a FIDO interface
// of the HID class and opens its hidraw node. It is pure Go (cgo off, the standard library and golang.org/x/sys only). The
// protocol over the frames is the package ctaphid (atoom.id/key/usbhid/ctaphid), and the simulated key is usbhidtest.
//
// # What it offers
//
//   - Discover reads a sysfs USB tree and lists the devices with a FIDO HID interface (interface class 0x03 and a report
//     descriptor with a top-level collection of usage page 0xF1D0). It opens no device node and sends nothing. The directory to
//     read is a parameter; DiscoverHost reads the real tree of the machine.
//   - Candidate.Open opens the hidraw node of one candidate. It looks at the path first without opening the device, opens only a
//     character device with the major and minor number that sysfs gave, and reads sysfs again after the open: the name
//     /dev/hidrawN is never trusted.
//
// A Device has no method that sends or reads a frame. The frames are reached only by the packages of this module, so that no
// program can send a command that ctaphid does not know.
//
// # The same key as the smart card side
//
// A key with several interfaces is one USB device in sysfs. A program that holds a smart card candidate (usbccid) gives its
// port path, bus and device number to the Filter, and gets the passkey interface of that same device.
//
// # How the node is held
//
// The node is opened O_RDWR and O_CLOEXEC, blocking, and kept as a raw descriptor that the Go runtime does not watch. A call
// waits on it with poll(2), with a timeout, and then reads or writes in the same goroutine. A second descriptor (an eventfd) in
// the same poll wakes that wait. Another form of this (a non-blocking file in the runtime's poller, read and written by two
// threads) was seen to get no answer to the CANCEL of a request.
//
// A write has no bound of its own: a hidraw node always reports that it can be written, and the write blocks until the kernel's
// USB timeout, about 5 seconds, when the device does not take the report.
//
// # Other programs
//
// Open takes an exclusive advisory lock (flock) on the node without waiting, as libfido2 does, and holds it until the Device is
// closed. A node that is locked already is ErrBusyElsewhere and nothing is sent. A program that takes no lock is not held
// back: it may use the node at the same time, and each gets a copy of every input report.
//
// # What it never does
//
// It never detaches a kernel driver, so that the key stays usable for every other program, and it never resets the device.
//
// # Errors
//
// ErrGone (unplugged or failed), ErrClosed, ErrBusyElsewhere, ErrInUse (the Device is held by a ctaphid.Key), ErrNotHIDNode,
// ErrWrongDevice and
// ErrNotSupported (any system but Linux on amd64 or arm64; the package still builds there).
//
// # Safety rule for tests
//
// A test of this module or of a program above it must never open a node under /dev and never read the real /sys/bus/usb tree:
// a machine that runs the tests may have real security keys plugged in. Tests give Discover a made-up tree under t.TempDir()
// and use usbhidtest above.
package usbhid
