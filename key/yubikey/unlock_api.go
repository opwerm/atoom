package yubikey

import (
	"context"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
)

// Unlocker is the unlock service in Go, for a host in the driver's own process: the same calls as UnlockService, with the same rules,
// refusals and journal lines and the same implementation (docs/card-service.md, "Unlock in Go").
//
// It gives the driver the PIN that the keys wait for. As with UnlockHandler, a host hands it only to where an administrator, or the
// person at the card, reaches it, and never to the callers of the key-store service.
//
// Every error that a method returns is a *CardError, with the sentinels of the card calls (ErrCardWrongSecret and the others).
type Unlocker interface {
	// Status says whether the driver holds a PIN and how many tries the PIN has left. It sends no PIN and spends nothing. A card that
	// cannot be reached is no error here: the tries are then unknown.
	Status(ctx context.Context) (PINStatus, error)
	// Unlock gives the PIN to the card once. THE CALLER OWNS pin: the driver does not write it, does not keep the slice, and the
	// caller wipes it. The caller does not change the slice while the call runs. After success the driver holds a copy of its own in locked memory, as hold says, until it wipes it. A wrong
	// PIN spends a try (ErrCardWrongSecret; TriesLeft).
	Unlock(ctx context.Context, pin []byte, hold PINHold) error
	// Lock wipes the PIN that the driver holds and ends the card's verification of it. An error because the call never got the card
	// (busy, a context that ended) means that the PIN is still held.
	Lock(ctx context.Context) error
}

// Unlocker returns the unlock service in Go. It needs no option: it is what UnlockHandler serves.
func (s *Service) Unlocker() Unlocker { return unlocker{s} }

// PINHold says how long the driver holds the PIN after Unlock.
type PINHold int32

// The holds. The zero value is PINHoldOperation.
const (
	// PINHoldOperation: for one operation of a key with the PIN policy always; a key with the policy once is served for the session.
	PINHoldOperation PINHold = iota
	// PINHoldSession: for the session of the card. Refused while a declared key has the PIN policy always and the touch policy never.
	PINHoldSession
)

// PINStatus is what Status says.
type PINStatus struct {
	// Locked: the driver holds no PIN.
	Locked bool
	// TriesLeft is the number of tries left of the PIN, and means something only when TriesKnown: 0 is then blocked, and 15 is 15 or
	// more. TriesKnown is false when the card does not say, cannot be reached, or hides the counter because the PIN is verified.
	TriesLeft  int
	TriesKnown bool
}

// unlocker is Unlocker over the implementation of the unlock service: it holds no rule.
type unlocker struct{ s *Service }

func (u unlocker) Status(ctx context.Context) (PINStatus, error) {
	locked, retries, cerr := u.s.pinStatus(ctx)
	if cerr != nil {
		return PINStatus{}, cerr
	}
	st := PINStatus{Locked: locked}
	if retries >= 0 {
		st.TriesLeft, st.TriesKnown = int(retries), true
	}
	return st, nil
}

func (u unlocker) Unlock(ctx context.Context, pin []byte, hold PINHold) error {
	// A value that is none of the two goes on as one that the implementation refuses.
	h := keyv1alpha1.PinHold(-1)
	switch hold {
	case PINHoldOperation:
		h = keyv1alpha1.PinHold_PIN_HOLD_OPERATION
	case PINHoldSession:
		h = keyv1alpha1.PinHold_PIN_HOLD_SESSION
	}
	return asError(u.s.unlockPIN(ctx, pin, h))
}

func (u unlocker) Lock(ctx context.Context) error { return asError(u.s.lockPIN(ctx)) }
