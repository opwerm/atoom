// Package ctaphid asks a security key the two things that change nothing on it, over the passkey (FIDO) HID interface: what it
// is (authenticatorGetInfo) and which key a person touches (authenticatorSelection, which makes the key blink). It also reads
// the serial number of a key, so that a program can tell that the passkey side and the smart card side are the same key. It
// speaks the CTAPHID frames of CTAP 2 over a usbhid.Device.
//
// # What can be sent
//
// A caller sends CommandInfo and CommandSelection, each only when Options.Allow names it; an empty Allow allows nothing.
// Key.Serial sends the vendor command 0x42 of the transport, page 0, by itself and returns only the serial number; it sends it
// only to a device of the vendor whose command this is, from version 4.1 on. SelectOne sends getInfo by itself before the
// selection. There is no way to send anything else: no raw frame, no WINK, no LOCK,
// no U2F message and no reset.
//
// # A request is never left open
//
// Do needs a context with a deadline. While the key waits it sends keepalives, and onWait is told when their status changes:
// Processing (the key works) or TouchNeeded (the person is to touch it now). Whenever a call gives up while its request is
// open (the context ended, the deadline passed, an error, Close from another goroutine, a panic of onWait, 2 seconds with
// nothing from the key), it sends CANCEL and reads the final answer for CancelWait, sending CANCEL again when a keepalive
// follows, at most every 100 ms:
//
//   - The final answer is a success: the call succeeds, also when the caller had given up. The key was touched.
//   - The final answer is "cancelled": the call returns the reason it gave up (errors.Is(err, context.Canceled),
//     context.DeadlineExceeded or ErrClosed).
//   - No final answer comes: ErrStillWaiting. The key may go on waiting: ask the person to unplug it, and not to touch it.
//   - The device is gone: ErrGone. What the key did is unknown, and the call is never a success. Some errors of the USB layer
//     count as gone while the key is still plugged in; their text says to unplug it.
//   - The key had gone silent and answers the CANCEL: it is free, and the error is ErrSilent.
//   - The key had gone silent and answers nothing: ErrAnswerLost.
//
// The times above are not the whole time of a call. A hidraw node always reports that it can be written, and a write to it can
// block until the kernel's USB timeout, about 5 seconds. Nothing here ends such a write, so a call, Close and SelectOne can
// return that much later than their deadline.
//
// A program that is killed runs no code, so its request stays open in the key. A later program then gets ErrBusyElsewhere,
// which unplugging the key ends.
//
// # Several keys
//
// SelectOne asks each key what it is, runs one selection on each key that lists FIDO_2_1 or FIDO_2_3, cancels the others at the first touch
// and waits for all of them. It tells while it runs which keys wait and which failed: a person should touch only a key that
// blinks, because a touch of a key that does not can type a code into the window in front. Two touches are reported as two: the
// caller decides.
//
// # Other programs
//
// Several programs may talk to one key, and each receives a copy of every frame. A Key takes only the frames of its own channel,
// and takes the answer to its INIT only with its own nonce. While a Key is open, its device node is locked (an advisory flock,
// as libfido2 takes it): a program that takes the same lock waits or fails, and one that does not is not held back. A key that
// is busy is asked again for about a second.
//
// # Errors, logs and secrets
//
// The package writes no log. An error holds no serial number, no channel number and no byte from the key. After ErrGone,
// ErrStillWaiting, ErrAnswerLost or ErrProtocol a Key sends nothing more and every later call returns the same: close it and open again.
package ctaphid
