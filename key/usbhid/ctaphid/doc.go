// Package ctaphid asks a security key the two things that change nothing on it, over the passkey (FIDO) HID interface: what it
// is (authenticatorGetInfo) and which key a person touches (authenticatorSelection, which makes the key blink). It also reads
// the serial number of a key, so that a program can tell that the passkey side and the smart card side are the same key. It
// speaks the CTAPHID frames of CTAP 2 over a usbhid.Device.
//
// # What can be sent
//
// A caller sends CommandInfo and CommandSelection, each only when Options.Allow names it; an empty Allow allows nothing.
// Key.Serial sends the vendor command 0x42 of the transport, page 0, by itself and returns only the serial number; it sends it
// only to a device of the vendor whose command this is. There is no way to send anything else: no raw frame, no WINK, no LOCK,
// no U2F message and no reset.
//
// # A request is never left open
//
// Do needs a context with a deadline. While the key waits it sends keepalives, and onWait is told when their status changes:
// Processing (the key works) or TouchNeeded (the person is to touch it now). Whenever a call gives up while its request is
// open (the context ended, the deadline passed, an error, Close from another goroutine, a panic of onWait), it sends CANCEL and
// reads the final answer for at most CancelWait:
//
//   - The final answer is a success: the call succeeds, also when the caller had given up. The key was touched.
//   - The final answer is "cancelled": the call returns the reason it gave up (errors.Is(err, context.Canceled),
//     context.DeadlineExceeded or ErrClosed).
//   - No final answer comes: ErrStillWaiting. The key may go on waiting: ask the person to unplug it, and not to touch it.
//   - The device is gone: ErrGone. What the key did is unknown, and the call is never a success.
//
// A program that is killed runs no code, so its request stays open in the key. A later program then gets ErrBusyElsewhere,
// which unplugging the key ends.
//
// # Several keys
//
// SelectOne runs one selection on each key, cancels the others at the first touch and waits for all of them. Two touches are
// reported as two: the caller decides.
//
// # Other programs
//
// Several programs may talk to one key, and each receives a copy of every frame. A Key takes only the frames of its own channel,
// and takes the answer to its INIT only with its own nonce.
//
// # Errors, logs and secrets
//
// The package writes no log. An error holds no serial number, no channel number and no byte from the key. After ErrGone,
// ErrStillWaiting or ErrProtocol a Key sends nothing more and every later call returns the same: close it and open again.
package ctaphid
