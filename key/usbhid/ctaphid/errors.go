package ctaphid

import (
	"errors"

	"atoom.id/key/usbhid"
)

// ErrGone and ErrClosed are the values of usbhid: the device is unplugged or failed, and the Key was closed.
var (
	ErrGone   = usbhid.ErrGone
	ErrClosed = usbhid.ErrClosed
)

var (
	// ErrStillWaiting means that the request was given up, CANCEL was sent and no final answer came: the key may go on
	// waiting. Ask the person to unplug it, and not to touch it.
	ErrStillWaiting = errors.New("ctaphid: the key did not answer the cancel and may still be waiting: unplug it, do not touch it")
	// ErrBusyElsewhere means that the key works on the request of another channel (another program, or one that was killed).
	ErrBusyElsewhere = errors.New("ctaphid: the key is busy for another program: close its window, or unplug the key")
	// ErrProtocol means that the key sent frames that the protocol does not allow.
	ErrProtocol = errors.New("ctaphid: the key sent a frame that the protocol does not allow")
	// ErrNoAnswer means that the key did not answer the opening of a channel.
	ErrNoAnswer = errors.New("ctaphid: the key did not answer")
	// ErrNoSerial means that the key gave no serial number: it has no such command, or its answer was not as expected.
	ErrNoSerial = errors.New("ctaphid: the key gives no serial number")

	// ErrNoDeadline means that the context of Do, Serial or SelectOne has no deadline.
	ErrNoDeadline = errors.New("ctaphid: the context needs a deadline")
	// ErrUnknownCommand means a command that this package does not send.
	ErrUnknownCommand = errors.New("ctaphid: not a command of this package")
	// ErrNotAllowed means a command that Options.Allow does not name.
	ErrNotAllowed = errors.New("ctaphid: the options do not allow this command")
	// ErrBody means a body given to a command that takes none.
	ErrBody = errors.New("ctaphid: this command takes no body")
	// ErrInUse means that another call on the Key has not ended.
	ErrInUse = errors.New("ctaphid: another request is open on this key")
	// ErrNoKeys means that SelectOne got no key, or a nil one, or one key twice.
	ErrNoKeys = errors.New("ctaphid: SelectOne needs keys, each one once")

	// ErrCancelled is the answer of a key that ended a request as cancelled, which this Key had not asked for.
	ErrCancelled = errors.New("ctaphid: the key ended the request as cancelled")
	// ErrTouchTimeout is the answer of a key that gave up waiting for a person.
	ErrTouchTimeout = errors.New("ctaphid: nobody touched the key in its own time")
	// ErrDenied is the answer of a key that refused the request because the person did.
	ErrDenied = errors.New("ctaphid: the request was denied on the key")
	// ErrNoSuchCommand is the answer of a key that does not know the command.
	ErrNoSuchCommand = errors.New("ctaphid: the key does not know this command")
	// ErrRefused is any other error answer of the key.
	ErrRefused = errors.New("ctaphid: the key refused the request")
)
