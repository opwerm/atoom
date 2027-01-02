// Package usbhidtest is TEST-ONLY support for the tests of programs that talk to a security key over atoom.id/key/usbhid/ctaphid:
// a simulated key behind a real usbhid.Device, on a virtual clock. No program imports it, and it holds nothing that opens a
// device or reads the sysfs tree of the machine.
//
//	clock := usbhidtest.NewClock()
//	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{TouchAfter: 3})
//	key, _ := ctaphid.Open(ctx, sim.Device(), ctaphid.Options{Allow: []ctaphid.Command{ctaphid.CommandSelection}, Clock: clock})
//	defer key.Close()
//	_, err := key.Do(ctx, ctaphid.CommandSelection, nil, nil)
//
// # What it models
//
// The channels, the answer to INIT, getInfo, selection, the vendor command that reads the device information, keepalives,
// CANCEL and "busy". A touch is given by Touch or, after a number of keepalives, by Spec.TouchAfter. The faults of Spec and of
// the methods: a key that goes silent or quiet, a dropped CANCEL, a short busy, a touch and a CANCEL that cross, a late answer,
// an unplugged device, frames of other channels, wrong order, too long, too short, no vendor command.
//
// Time moves only when the host reads: a read that finds nothing due moves the clock to the next frame, or by its timeout. A
// context is not on this clock: a test ends it itself, usually from OnFrame.
package usbhidtest

import (
	"encoding/binary"
	"slices"
	"sync"
	"time"

	"atoom.id/key/usbhid"
	"atoom.id/key/usbhid/internal/wire"
)

// Spec says what the key is and how it misbehaves. The zero Spec is a correct key of the vendor whose vendor command
// ctaphid.Key.Serial sends.
type Spec struct {
	// VendorID is the USB vendor id of the device; zero is 0x1050.
	VendorID uint16
	// Serial is the serial number; zero is 12345678.
	Serial uint32
	// Info is the CBOR answer to getInfo; nil is a map that lists the version FIDO_2_1.
	Info []byte
	// Version is the version of the key in the answer to INIT; zero is 5.7.0.
	Version [3]byte
	// Busy answers this many requests with "busy" before it takes one.
	Busy int
	// DropCancels ignores this many CANCELs: the key goes on with its keepalives.
	DropCancels int
	// Quiet: after the first keepalive of a selection the key sends nothing more and ignores CANCEL and a touch, as when its
	// answer was lost.
	Quiet bool
	// Mute: after the first keepalive of a selection the key sends no more keepalives, but it still obeys CANCEL and a
	// touch.
	Mute bool
	// Statuses are the statuses of the keepalives of a selection, in order; the last one repeats. Nil is "touch needed".
	Statuses []byte
	// KeepAlive is the time between keepalives; zero is 100 ms.
	KeepAlive time.Duration
	// TouchAfter touches the key after this many keepalives of a selection; zero never.
	TouchAfter int
	// Delay is how late the answers of getInfo and of the device information come.
	Delay time.Duration
	// LateAnswer is how late the final answer to a CANCEL comes.
	LateAnswer time.Duration
	// CrossTouch is a touch and a CANCEL that cross: the key answers a CANCEL with success.
	CrossTouch bool
	// Silent: from a selection on, the key sends one "touch needed", then "processing" for ever, and ignores CANCEL, INIT and a
	// touch.
	Silent bool
	// NoSerial: the key has no vendor command for the device information.
	NoSerial bool
	// DeviceInfo replaces the answer to the vendor command.
	DeviceInfo []byte
	// Foreign puts a frame of another channel before each frame of the key.
	Foreign bool
	// WrongOrder numbers the following frames of an answer wrongly.
	WrongOrder bool
	// TooLong announces an answer longer than a message can be.
	TooLong bool
	// ShortFrame sends the frames of answers one byte short.
	ShortFrame bool
}

// Message is one message the host sent: the CTAPHID command byte without its first-frame bit, and the data.
type Message struct {
	Cmd  byte
	Data []byte
}

const (
	hidInit       = 0x06
	hidCBOR       = 0x10
	hidCancel     = 0x11
	hidKeepalive  = 0x3B
	hidError      = 0x3F
	hidDeviceInfo = 0x42

	broadcast = 0xFFFFFFFF
	// Foreign is the channel of the other program in the frames of Spec.Foreign.
	foreign = 0xF0F0F0F0
)

type item struct {
	due  time.Time
	data []byte
}

// Key is the simulated key. It is safe for use from several goroutines.
type Key struct {
	clock *Clock

	mu       sync.Mutex
	spec     Spec
	dev      *usbhid.Device
	queue    []item
	woken    bool
	gone     bool
	closed   bool
	occupied bool
	silent   bool // it has gone silent

	open      bool // a selection is open, on openOn
	openOn    uint32
	nextAlive time.Time
	alive     int // keepalives of the open selection

	channel  uint32
	frames   int
	unplugAt int
	hook     func(int)
	sent     []Message
}

// NewKey returns a simulated key on clock.
func NewKey(clock *Clock, spec Spec) *Key {
	if spec.VendorID == 0 {
		spec.VendorID = 0x1050
	}
	if spec.Serial == 0 {
		spec.Serial = 12345678
	}
	if spec.Info == nil {
		spec.Info = append([]byte{0xA1, 0x01, 0x81, 0x68}, "FIDO_2_1"...)
	}
	if spec.Version == [3]byte{} {
		spec.Version = [3]byte{5, 7, 0}
	}
	if spec.Statuses == nil {
		spec.Statuses = []byte{2}
	}
	if spec.KeepAlive == 0 {
		spec.KeepAlive = 100 * time.Millisecond
	}
	return &Key{clock: clock, spec: spec, channel: 0x01020300}
}

// Device returns the open device of the key: the same one at each call, and a new one after the host closed it, as for a
// program that starts later.
func (k *Key) Device() *usbhid.Device {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.dev == nil || k.closed {
		k.closed, k.woken, k.queue = false, false, nil
		k.dev, _ = wire.NewDevice(&link{k}, k.spec.VendorID).(*usbhid.Device)
	}
	return k.dev
}

// Touch is the person's touch. It does something only while a selection is open and the key has not gone silent.
func (k *Key) Touch() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.touch()
}

func (k *Key) touch() {
	if k.open && !k.silent && !k.spec.Quiet {
		k.open = false
		k.answer(k.openOn, hidCBOR, []byte{0x00}, 0)
	}
}

// Occupy makes the key work on the request of another program, or ends that.
func (k *Key) Occupy(busy bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.occupied = busy
}

// Unplug removes the device: every later read and write is usbhid.ErrGone.
func (k *Key) Unplug() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gone = true
}

// UnplugAt removes the device when frame number n would move; frames are counted in both directions from 1.
func (k *Key) UnplugAt(n int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.unplugAt = n
}

// OnFrame calls fn after each frame that moved, with its number, with no lock held.
func (k *Key) OnFrame(fn func(n int)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.hook = fn
}

// Sent lists the messages the host sent.
func (k *Key) Sent() []Message {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.sent)
}

// Waiting reports whether a selection is open in the key: it blinks.
func (k *Key) Waiting() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.open
}

// Closed reports whether the host closed the device.
func (k *Key) Closed() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closed
}

// frame counts one frame and unplugs the device when it is the one of UnplugAt. k.mu is held.
func (k *Key) frame() error {
	if k.unplugAt != 0 && k.frames+1 >= k.unplugAt {
		k.gone = true
	}
	if k.gone {
		return usbhid.ErrGone
	}
	k.frames++
	return nil
}

// moved calls the hook after a frame.
func (k *Key) moved() {
	k.mu.Lock()
	fn, n := k.hook, k.frames
	k.mu.Unlock()
	if fn != nil {
		fn(n)
	}
}

// frames cuts a message into frames.
func frames(channel uint32, cmd byte, data []byte) [][]byte {
	f := make([]byte, wire.FrameSize)
	binary.BigEndian.PutUint32(f, channel)
	f[4] = cmd | 0x80
	binary.BigEndian.PutUint16(f[5:], uint16(len(data))) //nolint:gosec // the answers of a test are short
	n := copy(f[7:], data)
	out := [][]byte{f}
	for seq := byte(0); n < len(data); seq++ {
		f = make([]byte, wire.FrameSize)
		binary.BigEndian.PutUint32(f, channel)
		f[4] = seq
		n += copy(f[5:], data[n:])
		out = append(out, f)
	}
	return out
}

func (k *Key) push(due time.Time, f []byte) {
	if k.spec.Foreign {
		// A frame that would be a success on our channel.
		k.queue = append(k.queue, item{due, frames(foreign, hidCBOR, []byte{0x00})[0]})
	}
	k.queue = append(k.queue, item{due, f})
	slices.SortStableFunc(k.queue, func(a, b item) int { return a.due.Compare(b.due) })
}

// answer queues the answer to a request, with the faults of the Spec.
func (k *Key) answer(channel uint32, cmd byte, data []byte, after time.Duration) {
	due := k.clock.Now().Add(after)
	for i, f := range frames(channel, cmd, data) {
		if k.spec.TooLong && i == 0 {
			f[5], f[6] = 0xFF, 0xFF
		}
		if k.spec.WrongOrder && i > 0 {
			f[4]++
		}
		if k.spec.ShortFrame {
			f = f[:len(f)-1]
		}
		k.push(due, f)
	}
}

// receive is what the key does with a frame of the host. Every message of the host is one frame.
func (k *Key) receive(f []byte) {
	channel, cmd := binary.BigEndian.Uint32(f), f[4]&0x7F
	data := slices.Clone(f[7 : 7+min(int(binary.BigEndian.Uint16(f[5:])), len(f)-7)])
	k.sent = append(k.sent, Message{Cmd: cmd, Data: data})
	switch cmd {
	case hidInit:
		if k.silent || channel != broadcast || len(data) != 8 {
			return
		}
		k.channel++
		if k.spec.Foreign {
			// The answer to another program's INIT, with its nonce.
			other := append(make([]byte, 8), 0xF0, 0xF0, 0xF0, 0xF0, 2, 5, 7, 0, 5)
			k.push(k.clock.Now(), frames(broadcast, hidInit, other)[0])
		}
		out := binary.BigEndian.AppendUint32(slices.Clone(data), k.channel)
		v := k.spec.Version
		out = append(out, 2, v[0], v[1], v[2], 0x05)
		k.push(k.clock.Now(), frames(broadcast, hidInit, out)[0])
	case hidCancel:
		if k.spec.DropCancels > 0 {
			k.spec.DropCancels--
			return
		}
		if !k.silent && !k.spec.Quiet && k.open && channel == k.openOn {
			k.open = false
			status := byte(0x2D)
			if k.spec.CrossTouch {
				status = 0x00
			}
			k.answer(channel, hidCBOR, []byte{status}, k.spec.LateAnswer)
		}
	case hidCBOR, hidDeviceInfo:
		if k.open || k.occupied || k.silent || k.spec.Busy > 0 {
			k.spec.Busy = max(k.spec.Busy-1, 0)
			k.push(k.clock.Now(), frames(channel, hidError, []byte{0x06})[0])
			return
		}
		if cmd == hidDeviceInfo {
			k.deviceInfo(channel)
			return
		}
		k.command(channel, data)
	default:
		k.push(k.clock.Now(), frames(channel, hidError, []byte{0x01})[0])
	}
}

func (k *Key) command(channel uint32, data []byte) {
	switch {
	case len(data) == 1 && data[0] == 0x04:
		k.answer(channel, hidCBOR, append([]byte{0x00}, k.spec.Info...), k.spec.Delay)
	case len(data) == 1 && data[0] == 0x0B:
		k.open, k.openOn, k.alive = true, channel, 0
		k.nextAlive = k.clock.Now().Add(k.spec.KeepAlive)
		k.silent = k.spec.Silent
	default:
		k.answer(channel, hidCBOR, []byte{0x01}, 0)
	}
}

func (k *Key) deviceInfo(channel uint32) {
	if k.spec.NoSerial {
		k.push(k.clock.Now(), frames(channel, hidError, []byte{0x01})[0])
		return
	}
	out := k.spec.DeviceInfo
	if out == nil {
		fields := []byte{0x01, 0x02, 0x02, 0x3F}
		fields = append(fields, 0x02, 0x04)
		fields = binary.BigEndian.AppendUint32(fields, k.spec.Serial)
		fields = append(fields, 0x05, 0x03, 5, 7, 0)
		out = append([]byte{byte(len(fields))}, fields...) //nolint:gosec // 15 bytes
	}
	k.answer(channel, hidDeviceInfo, out, k.spec.Delay)
}

// keepalive queues the next keepalive of the open selection, and the touch after it.
func (k *Key) keepalive() {
	var status byte
	if k.silent {
		status = 1
		if k.alive == 0 {
			status = 2
		}
	} else {
		status = k.spec.Statuses[min(k.alive, len(k.spec.Statuses)-1)]
	}
	k.alive++
	k.push(k.nextAlive, frames(k.openOn, hidKeepalive, []byte{status})[0])
	k.nextAlive = k.nextAlive.Add(k.spec.KeepAlive)
	if k.alive == k.spec.TouchAfter {
		k.touch()
	}
}

// link is the wire.Link of the key.
type link struct{ k *Key }

// WriteFrame implements wire.Link.
func (l *link) WriteFrame(f *[wire.FrameSize]byte, _ time.Duration) error {
	k := l.k
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return usbhid.ErrClosed
	}
	if err := k.frame(); err != nil {
		k.mu.Unlock()
		return err
	}
	k.receive(f[:])
	k.mu.Unlock()
	k.moved()
	return nil
}

// ReadFrame implements wire.Link.
func (l *link) ReadFrame(p []byte, timeout time.Duration) (int, error) {
	n, err := l.k.read(p, timeout)
	if err == nil {
		l.k.moved()
	}
	return n, err
}

func (k *Key) read(p []byte, timeout time.Duration) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return 0, usbhid.ErrClosed
	}
	if k.gone {
		return 0, usbhid.ErrGone
	}
	now := k.clock.Now()
	if len(k.queue) == 0 || k.queue[0].due.After(now) {
		if k.woken {
			k.woken = false
			return 0, wire.ErrWoken
		}
		end := now.Add(timeout)
		hushed := k.alive > 0 && (k.spec.Quiet || k.spec.Mute)
		if k.open && !hushed && !k.nextAlive.After(end) && (len(k.queue) == 0 || k.nextAlive.Before(k.queue[0].due)) {
			k.clock.reach(k.nextAlive)
			k.keepalive()
		}
		if len(k.queue) == 0 || k.queue[0].due.After(end) {
			k.clock.reach(end)
			return 0, wire.ErrTimeout
		}
	}
	if err := k.frame(); err != nil {
		return 0, err
	}
	head := k.queue[0]
	k.queue = k.queue[1:]
	k.clock.reach(head.due)
	return copy(p, head.data), nil
}

// Wake implements wire.Link.
func (l *link) Wake() {
	l.k.mu.Lock()
	defer l.k.mu.Unlock()
	l.k.woken = true
}

// Close implements wire.Link.
func (l *link) Close() error {
	l.k.mu.Lock()
	defer l.k.mu.Unlock()
	l.k.closed = true
	return nil
}
