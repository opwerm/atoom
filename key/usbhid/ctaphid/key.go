package ctaphid

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"atoom.id/key/usbhid"
	"atoom.id/key/usbhid/internal/wire"
)

// Command is a CTAP2 command that a caller can ask for.
type Command byte

// The commands. There are no others.
const (
	// CommandInfo (authenticatorGetInfo) asks what the key is. It needs no touch.
	CommandInfo Command = 0x04
	// CommandSelection (authenticatorSelection) makes the key blink until a person touches it. It changes nothing on the key.
	CommandSelection Command = 0x0B
)

// Status is what a key says while it works on a request.
type Status byte

// The statuses of a keepalive.
const (
	Processing  Status = 1
	TouchNeeded Status = 2
)

// The CTAP2 status bytes of an answer that are told apart.
const (
	ctapOK            byte = 0x00
	ctapInvalidCmd    byte = 0x01
	ctapDenied        byte = 0x27
	ctapCancelled     byte = 0x2D
	ctapTouchTimeout  byte = 0x2F
	ctapActionTimeout byte = 0x3A
)

const (
	// CancelWait is how long a call reads for the final answer after it sent CANCEL. It counts from the moment the write of
	// CANCEL returned.
	CancelWait = time.Second
	// openWait is how long Open waits for the answer to its INIT.
	openWait = time.Second
	// writeWait is the wait for the node to be writable before a frame is written. A hidraw node always is: the write itself can
	// block until the kernel's USB timeout, about 5 seconds, and nothing here ends it earlier.
	writeWait = time.Second
	// readSlice is the longest one wait for a frame; the end of the context and Close wake it at once.
	readSlice = time.Second
	// silenceWait is how long a request waits for a frame of its channel before it takes the answer for lost. A key that works
	// or waits for a touch sends a keepalive many times a second.
	silenceWait = 2 * time.Second
	// A key that says it is busy is asked again every busyPause, until busyWait has passed since the first time.
	busyWait  = time.Second
	busyPause = 100 * time.Millisecond
	// cancelAgain is the least time from one CANCEL to the next of the same request.
	cancelAgain = 100 * time.Millisecond
	// slowWrite is a write of a second CANCEL that was slow: no further one is sent.
	slowWrite = 500 * time.Millisecond
	// initAnswer is the shortest answer to INIT: nonce, channel, four version bytes and the capabilities.
	initAnswer = 8 + 4 + 5
)

// Clock is the clock that a Key measures all its waits with.
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// Options are the choices of Open.
type Options struct {
	// Allow names the commands that Do may send. It is required: empty allows nothing (Serial needs no entry).
	Allow []Command
	// Clock is for tests; nil is the real clock.
	Clock Clock
}

// Key is one channel to one key. One request is open at a time: a second call while one runs is ErrInUse. Close may be called
// from any goroutine.
type Key struct {
	dev     *usbhid.Device
	link    wire.Link
	vendor  uint16
	channel uint32
	// major and minor are the version of the key, from the answer to INIT.
	major, minor byte
	allow        []Command
	clock        Clock

	closing atomic.Bool

	mu     sync.Mutex // held while a request is open
	closed bool
	dead   error // ErrGone, ErrStillWaiting, ErrAnswerLost or ErrProtocol: nothing more is sent
}

// Open takes the device and asks the key for a channel of its own. It waits at most a second, and no longer than ctx. On success
// the Key owns the device and Close closes it; on failure the device stays the caller's.
func Open(ctx context.Context, d *usbhid.Device, o Options) (*Key, error) {
	for _, c := range o.Allow {
		if c != CommandInfo && c != CommandSelection {
			return nil, ErrUnknownCommand
		}
	}
	link, vendor, err := wire.Take(d)
	if err != nil {
		return nil, err
	}
	k := &Key{dev: d, link: link, vendor: vendor, allow: slices.Clone(o.Allow), clock: o.Clock}
	if k.clock == nil {
		k.clock = realClock{}
	}
	if err := k.init(ctx); err != nil {
		wire.Release(d)
		return nil, err
	}
	return k, nil
}

// init allocates the channel: INIT on the broadcast channel with a nonce of our own. Another program's INIT and its answer pass
// by too, and only the answer that holds our nonce is taken. No request is open on a channel yet, so there is nothing to cancel.
func (k *Key) init(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:]) // it never fails
	stop := context.AfterFunc(ctx, k.link.Wake)
	defer stop()
	if err := k.link.WriteFrame(newFrame(broadcast, hidInit, nonce[:]), writeWait); err != nil {
		return fmt.Errorf("ctaphid: open: %w", err)
	}
	var asm assembler
	buf := make([]byte, frameSize+1)
	deadline := k.clock.Now().Add(openWait)
	busy := false
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("ctaphid: open: %w", err)
		}
		left := deadline.Sub(k.clock.Now())
		if left <= 0 {
			if busy {
				return fmt.Errorf("ctaphid: open: %w", ErrBusyElsewhere)
			}
			return ErrNoAnswer
		}
		n, err := k.link.ReadFrame(buf, left)
		switch {
		case errors.Is(err, wire.ErrWoken), errors.Is(err, wire.ErrTimeout):
			continue
		case err != nil:
			return fmt.Errorf("ctaphid: open: %w", err)
		case n != frameSize:
			return fmt.Errorf("ctaphid: open: %w", ErrProtocol)
		case binary.BigEndian.Uint32(buf) != broadcast:
			continue
		}
		m, done, err := asm.feed(buf[:n])
		if err != nil || !done {
			continue // another program's frames on the shared channel
		}
		if m.cmd == hidError && len(m.data) == 1 && m.data[0] == errChannelBusy {
			busy = true
		}
		if m.cmd != hidInit || len(m.data) < initAnswer || !bytes.Equal(m.data[:8], nonce[:]) {
			continue
		}
		k.channel = binary.BigEndian.Uint32(m.data[8:12])
		k.major, k.minor = m.data[13], m.data[14]
		if k.channel == 0 || k.channel == broadcast {
			return fmt.Errorf("ctaphid: open: %w", ErrProtocol)
		}
		return nil
	}
}

// Close closes the Key and the device. A request that is open is cancelled first, and Close returns after its final answer was
// read or given up on; a write that blocks holds it too (see Do). It is safe to call twice.
func (k *Key) Close() error {
	k.closing.Store(true)
	k.link.Wake()
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return nil
	}
	k.closed = true
	wire.Release(k.dev)
	return k.dev.Close()
}

// Do sends a command and returns the data of a successful answer (for CommandInfo the CBOR map, for CommandSelection nothing).
// ctx needs a deadline. The command takes no body: body must be empty. onWait, which may be nil, is called on a goroutine of its
// own when the status of the key changes; only TouchNeeded means "touch it now". It is told the newest status only: one that
// was not delivered when the next one or the answer came is dropped. It cannot stop the call or its cancel. A call that was
// already being handed over when ctx ended may still run, once, after Do returned; no other starts then. A panic of onWait goes
// on in the caller of Do, after the request was cancelled.
//
// A key that says it is busy is asked again for about a second; then the error is ErrBusyElsewhere. A key that sends nothing
// for 2 seconds is sent CANCEL: when it then gives its final answer it is free and the error is ErrSilent (a success stays a
// success), and when no answer comes it is ErrAnswerLost. Do can return some seconds after the end of ctx: after CANCEL it
// reads for CancelWait, and a write to a hidraw node can block until the kernel's USB timeout, about 5 seconds.
//
// Do does not check whether the key knows the command; SelectOne does.
//
// On every return the key is free, unless the error is ErrStillWaiting or ErrAnswerLost (or the key is gone: then nothing is
// known).
func (k *Key) Do(ctx context.Context, c Command, body []byte, onWait func(Status)) ([]byte, error) {
	if c != CommandInfo && c != CommandSelection {
		return nil, ErrUnknownCommand
	}
	if !slices.Contains(k.allow, c) {
		return nil, ErrNotAllowed
	}
	if len(body) != 0 {
		return nil, ErrBody
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, ErrNoDeadline
	}
	return k.do(ctx, c, onWait)
}

// do is Do without the checks of the arguments.
func (k *Key) do(ctx context.Context, c Command, onWait func(Status)) ([]byte, error) {
	n := newNotifier(onWait, k.link.Wake)
	defer n.finish(ctx) // after the request has ended and the Key is free again
	a, err := k.request(ctx, hidCBOR, []byte{byte(c)}, n)
	if err != nil {
		return nil, err
	}
	if len(a.data) == 0 {
		k.latch(ErrProtocol)
		return nil, ErrProtocol
	}
	status := a.data[0]
	if status == ctapOK {
		return a.data[1:], nil // a success stays one, also when the caller had given up
	}
	answer := statusError(status)
	switch {
	case a.gaveUp == nil:
		return nil, answer
	case status == ctapCancelled:
		return nil, fmt.Errorf("ctaphid: cancelled: %w", a.gaveUp)
	}
	return nil, fmt.Errorf("%w (given up: %w)", answer, a.gaveUp)
}

func statusError(s byte) error {
	switch s {
	case ctapInvalidCmd:
		return ErrNoSuchCommand
	case ctapDenied:
		return ErrDenied
	case ctapCancelled:
		return ErrCancelled
	case ctapTouchTimeout, ctapActionTimeout:
		return ErrTouchTimeout
	}
	return ErrRefused
}

// latch makes every later call fail with err.
func (k *Key) latch(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.dead == nil {
		k.dead = err
	}
}

// answer is what a request got: the data of the answer to its command, and why the call had given up before it came (nil when
// it had not).
type answer struct {
	data   []byte
	gaveUp error
}

// errOnWait is why a call gives up when onWait panicked; the panic itself goes on in the caller.
var errOnWait = errors.New("ctaphid: the function of the caller failed")

// request sends one message and reads until its answer. It is the only way a request goes out, and it holds the rule of CANCEL:
// whenever it stops reading while the request is open, it sends CANCEL and reads the final answer.
func (k *Key) request(ctx context.Context, cmd byte, payload []byte, n *notifier) (answer, error) {
	if !k.mu.TryLock() {
		if k.closing.Load() {
			return answer{}, ErrClosed
		}
		return answer{}, ErrInUse
	}
	defer k.mu.Unlock()
	switch {
	case k.closed || k.closing.Load():
		return answer{}, ErrClosed
	case k.dead != nil:
		return answer{}, k.dead
	}
	if err := ctx.Err(); err != nil {
		return answer{}, fmt.Errorf("ctaphid: %w", err)
	}
	stop := context.AfterFunc(ctx, k.link.Wake)
	defer stop()

	// One assembler for the whole request: an answer that is half read when the call gives up is read to its end.
	var asm assembler
	open := true
	defer func() { // a panic below: the request is not left open
		if open {
			k.dead = ErrStillWaiting
			if _, err := k.cancel(cmd, &asm); err == nil {
				k.dead = ErrProtocol
			}
		}
	}()

	var m message
	var gaveUp error
	first := k.clock.Now()
	for {
		m, gaveUp = k.send(ctx, &asm, cmd, payload, n)
		if gaveUp != nil || !busy(m) || k.clock.Now().Sub(first) >= busyWait {
			break
		}
		open = false // the key refused: nothing is open while we wait
		if err := k.pause(ctx, n); err != nil {
			n.drop()
			if errors.Is(err, ErrGone) {
				k.dead = ErrGone
				return answer{}, fmt.Errorf("ctaphid: %w", err)
			}
			return answer{}, fmt.Errorf("%w (given up: %w)", ErrBusyElsewhere, err)
		}
		open, asm = true, assembler{}
	}
	// The answer is there, or the call gives up: a status that was not told yet is out of date.
	n.drop()
	var err error
	if gaveUp != nil {
		m, err = k.cancel(cmd, &asm)
		// A silent key that answers the CANCEL after all is free: the answer was not lost.
		if err == nil && errors.Is(gaveUp, ErrAnswerLost) {
			gaveUp = ErrSilent
		}
		// A device that was gone gives no result, whatever else was read.
		if errors.Is(gaveUp, ErrGone) {
			err = gaveUp
		}
	}
	open = false

	switch {
	case errors.Is(err, ErrGone):
		k.dead = ErrGone
		return answer{}, fmt.Errorf("ctaphid: the result is unknown: %w", err)
	case err != nil && errors.Is(gaveUp, ErrAnswerLost):
		k.dead = ErrAnswerLost
		return answer{}, ErrAnswerLost
	case err != nil:
		k.dead = ErrStillWaiting
		if errors.Is(gaveUp, errOnWait) {
			return answer{}, err
		}
		return answer{}, fmt.Errorf("%w (given up: %w)", err, gaveUp)
	}
	if errors.Is(gaveUp, ErrProtocol) {
		k.dead = ErrProtocol
	}
	if m.cmd == hidError {
		e := errorAnswer(m.data)
		if gaveUp != nil {
			return answer{}, fmt.Errorf("%w (given up: %w)", e, gaveUp)
		}
		return answer{}, e
	}
	return answer{data: m.data, gaveUp: gaveUp}, nil
}

func errorAnswer(data []byte) error {
	if len(data) == 1 {
		switch data[0] {
		case errChannelBusy:
			return ErrBusyElsewhere
		case errInvalidCmd:
			return ErrNoSuchCommand
		}
	}
	return ErrRefused
}

// busy reports whether the key refused a request because it works on another one.
func busy(m message) bool {
	return m.cmd == hidError && len(m.data) == 1 && m.data[0] == errChannelBusy
}

// pause waits busyPause on the clock of the Key, reading and leaving out what comes. No request is open meanwhile. An error is
// why the wait ended early.
func (k *Key) pause(ctx context.Context, n *notifier) error {
	buf := make([]byte, frameSize+1)
	end := k.clock.Now().Add(busyPause)
	for {
		switch {
		case n.failed():
			return errOnWait
		case k.closing.Load():
			return ErrClosed
		case ctx.Err() != nil:
			return ctx.Err()
		}
		left := end.Sub(k.clock.Now())
		if left <= 0 {
			return nil
		}
		_, err := k.link.ReadFrame(buf, left)
		if err != nil && !errors.Is(err, wire.ErrWoken) && !errors.Is(err, wire.ErrTimeout) {
			return err
		}
	}
}

// send writes the request and reads until its answer (the answer to cmd, or an ERROR). An error means that it stops while the
// request may be open: the caller cancels.
func (k *Key) send(ctx context.Context, asm *assembler, cmd byte, payload []byte, n *notifier) (message, error) {
	if err := k.link.WriteFrame(newFrame(k.channel, cmd, payload), writeWait); err != nil {
		return message{}, fmt.Errorf("ctaphid: send: %w", err)
	}
	var last Status
	buf := make([]byte, frameSize+1)
	heard := k.clock.Now()
	silent := func() bool { return k.clock.Now().Sub(heard) >= silenceWait }
	for {
		switch {
		case n.failed():
			return message{}, errOnWait
		case k.closing.Load():
			return message{}, ErrClosed
		case ctx.Err() != nil:
			return message{}, ctx.Err()
		}
		// A frame that waits is read also when the time is up: the program may have been stopped for a while.
		size, err := k.link.ReadFrame(buf, max(min(readSlice, silenceWait-k.clock.Now().Sub(heard)), 0))
		switch {
		case errors.Is(err, wire.ErrTimeout) && silent():
			return message{}, ErrAnswerLost
		case errors.Is(err, wire.ErrWoken), errors.Is(err, wire.ErrTimeout):
			continue
		case err != nil:
			return message{}, fmt.Errorf("ctaphid: read: %w", err)
		case size != frameSize:
			return message{}, ErrProtocol
		case binary.BigEndian.Uint32(buf) != k.channel:
			if silent() {
				return message{}, ErrAnswerLost
			}
			continue // another program's frames
		}
		heard = k.clock.Now()
		m, done, err := asm.feed(buf[:size])
		switch {
		case err != nil:
			return message{}, err
		case !done:
			continue
		case m.cmd == cmd, m.cmd == hidError:
			return m, nil
		case m.cmd != hidKeepalive || len(m.data) != 1:
			return message{}, ErrProtocol
		}
		if s := Status(m.data[0]); s != last && (s == Processing || s == TouchNeeded) {
			last = s
			n.push(s)
		}
	}
}

// writeCancel sends CANCEL for the request of this channel.
func (k *Key) writeCancel() error {
	return k.link.WriteFrame(newFrame(k.channel, hidCancel, nil), writeWait)
}

// cancel sends CANCEL and reads the final answer of the request for at most CancelWait. A keepalive in that time says that the
// key still works on the request, so CANCEL is sent again, at most once in cancelAgain. It returns ErrStillWaiting when no
// final answer came, and ErrGone when the device is gone.
func (k *Key) cancel(cmd byte, asm *assembler) (message, error) {
	// A write that fails does not end this: the final answer may be there all the same.
	if err := k.writeCancel(); errors.Is(err, ErrGone) {
		return message{}, err
	}
	buf := make([]byte, frameSize+1)
	sent := k.clock.Now()
	deadline := sent.Add(CancelWait)
	again := true
	for {
		left := deadline.Sub(k.clock.Now())
		if left <= 0 {
			return message{}, ErrStillWaiting
		}
		size, err := k.link.ReadFrame(buf, left)
		switch {
		case errors.Is(err, wire.ErrWoken), errors.Is(err, wire.ErrTimeout):
			continue
		case errors.Is(err, ErrGone):
			return message{}, err
		case err != nil:
			return message{}, ErrStillWaiting
		case size != frameSize || binary.BigEndian.Uint32(buf) != k.channel:
			continue
		}
		m, done, err := asm.feed(buf[:size])
		switch {
		case err != nil || !done:
		case m.cmd == cmd || m.cmd == hidError:
			return m, nil
		case m.cmd == hidKeepalive && again && k.clock.Now().Sub(sent) >= cancelAgain:
			before := k.clock.Now()
			if err := k.writeCancel(); errors.Is(err, ErrGone) {
				return message{}, err
			}
			sent = k.clock.Now()
			// A write that blocked takes nothing from the time to read, and is not tried once more.
			if took := sent.Sub(before); took >= slowWrite {
				deadline, again = deadline.Add(took), false
			}
		}
	}
}
