package yubikey

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/yubikey/internal/piv"
)

// The reasons of the unlock service.
const (
	reasonPIN     = "pin"
	reasonBlocked = "pin_blocked"
	reasonMemory  = "memory"
	// reasonRetries: the card has one attempt left. A wrong PIN would block it and need the PUK; the driver does not send a PIN then.
	reasonRetries = "pin_retries"
)

// pinMin and pinMax are the lengths of a PIV PIN (6 to 8 octets).
const pinMin, pinMax = 6, 8

// UnlockHandler returns the Connect handler of the unlock service: a host mounts it only where an administrator, or the person at the
// card, reaches it, and never beside the key-store service for its callers.
func (s *Service) UnlockHandler(opts ...connect.HandlerOption) (string, http.Handler) {
	return keyv1alpha1connect.NewUnlockServiceHandler(unlock{s: s}, codec.CoreHandlerOptions(opts...)...)
}

// unlock implements the unlock service over a Service: it decodes a request and calls the one implementation below, which the Go
// interface (Unlocker) calls too.
type unlock struct {
	keyv1alpha1connect.UnimplementedUnlockServiceHandler
	s *Service
}

// Status is pinStatus over RPC.
func (u unlock) Status(ctx context.Context, _ *connect.Request[keyv1alpha1.StatusRequest]) (*connect.Response[keyv1alpha1.StatusResponse], error) {
	locked, retries, cerr := u.s.pinStatus(ctx)
	if cerr != nil {
		return nil, cerr.wire
	}
	return connect.NewResponse(&keyv1alpha1.StatusResponse{Locked: locked, PinRetries: retries}), nil
}

// Unlock is unlockPIN over RPC. The PIN of the request is the driver's, and is cleared.
func (u unlock) Unlock(ctx context.Context, req *connect.Request[keyv1alpha1.UnlockRequest]) (*connect.Response[keyv1alpha1.UnlockResponse], error) {
	pin := req.Msg.GetPin()
	defer clear(pin)
	if cerr := u.s.unlockPIN(ctx, pin, req.Msg.GetHold()); cerr != nil {
		return nil, cerr.wire
	}
	return connect.NewResponse(&keyv1alpha1.UnlockResponse{}), nil
}

// Lock is lockPIN over RPC.
func (u unlock) Lock(ctx context.Context, _ *connect.Request[keyv1alpha1.LockRequest]) (*connect.Response[keyv1alpha1.LockResponse], error) {
	if cerr := u.s.lockPIN(ctx); cerr != nil {
		return nil, cerr.wire
	}
	return connect.NewResponse(&keyv1alpha1.LockResponse{}), nil
}

// bare is a refusal of an unlock call: the remote caller gets the refusal as it is, and the Go caller also the outcome, which says
// whether the PIN was sent.
func bare(cerr *connect.Error, out *cardv1alpha1.CardOutcome) *CardError {
	return &CardError{wire: cerr, outcome: out}
}

// pinStatus says whether the driver holds the PIN and how many tries the card allows (an empty VERIFY, which sends no PIN and spends
// nothing; -1 when the card cannot say or the PIN is verified, which hides the counter).
func (s *Service) pinStatus(ctx context.Context) (locked bool, retries int32, cerr *CardError) {
	release, refused := s.enter(ctx, "Status")
	if refused != nil {
		return false, -1, ended(ctx, bare(refused, notSent()))
	}
	defer release()
	if s.hold == keyv1alpha1.PinHold_PIN_HOLD_SESSION && s.d.now().Sub(s.used) > s.idle {
		s.lockLocked("the PIN held for the session reached its idle time")
	}
	retries = -1
	if sess, cerr := s.session(ctx, "Status"); cerr == nil {
		n, verified, err := sess.card.PINStatus(s.budget)
		switch {
		case err != nil && lost(err):
			s.drop("Status", err)
		case err != nil:
			s.log().Warn("the PIN counter could not be read", "error", err.Error())
		case err == nil && !verified:
			retries = int32(min(n, 15)) //nolint:gosec // a PIN counter is 15 at most
		}
	}
	return !s.pin.held(), retries, nil
}

// unlockPIN gives the PIN to the card once, and holds it as hold says (record 0026): by default it serves one operation of a key with
// the PIN policy always and is wiped after it; PIN_HOLD_SESSION holds it for the session of the card, which is refused while a declared
// key has the PIN policy always and the touch policy never. A key with the PIN policy once is served by the PIN for the session, as
// before. The PIN is put in locked memory first (a PIN the driver cannot keep is not sent), then tried once: a PIN the card refuses is
// wiped and never tried again, and a card with one try left, or none, is not sent a PIN. Every Unlock is checked by the card, also when
// the PIN is verified already: the verification is ended first, so that the counter can be read and no unchecked PIN is ever held.
//
// pin is the caller's: it is read, not written, and not kept.
func (s *Service) unlockPIN(ctx context.Context, pin []byte, hold keyv1alpha1.PinHold) *CardError {
	deny := func(code connect.Code, reason, field string) *CardError {
		return bare(s.refuse(ctx, "Unlock", code, reason, field), notSent())
	}
	if len(pin) < pinMin || len(pin) > pinMax {
		return deny(connect.CodeInvalidArgument, reasonPIN, "pin")
	}
	switch hold {
	case keyv1alpha1.PinHold_PIN_HOLD_UNSPECIFIED, keyv1alpha1.PinHold_PIN_HOLD_OPERATION:
		hold = keyv1alpha1.PinHold_PIN_HOLD_OPERATION
	case keyv1alpha1.PinHold_PIN_HOLD_SESSION:
		for _, e := range s.plan {
			if e.pin == piv.PINAlways && !e.needsTouch() {
				// The session form leaves no gesture of a person before each use of such a key.
				return deny(connect.CodeFailedPrecondition, reasonPINSession, "hold")
			}
		}
	default:
		return deny(connect.CodeInvalidArgument, reasonPIN, "hold")
	}
	release, refused := s.enter(ctx, "Unlock")
	if refused != nil {
		return ended(ctx, bare(refused, notSent()))
	}
	defer release()
	sess, refused := s.session(ctx, "Unlock")
	if refused != nil {
		cerr := bare(refused, notSent())
		cerr.cause = s.searchErr
		return cerr
	}
	if cerr := s.unlockSession(ctx, "Unlock", sess, pin, hold); cerr != nil {
		return cerr
	}
	// A person unlocked the board: a released PIN that the card refused before no longer stops the release.
	s.release.Unlocked()
	return nil
}

// unlockSession is the part of unlockPIN that reaches the card, which the PIN release uses too (TryPIN). The caller holds the card
// token, and pin and hold are checked.
func (s *Service) unlockSession(ctx context.Context, method string, sess *session, pin []byte, hold keyv1alpha1.PinHold) *CardError {
	deny := func(code connect.Code, reason, field string) *CardError {
		return bare(s.refuse(ctx, method, code, reason, field), notSent())
	}
	retries, verified, err := s.pinCounter(sess)
	switch {
	case err != nil:
		return bare(s.cardFailed(ctx, method, err), notSent())
	case verified:
		// The card says "verified" right after it was told to forget it: the counter cannot be read, so no PIN is sent.
		return deny(connect.CodeFailedPrecondition, reasonRetries, "pin")
	case retries == 0:
		return deny(connect.CodeFailedPrecondition, reasonBlocked, "pin")
	case retries == 1:
		return deny(connect.CodeFailedPrecondition, reasonRetries, "pin")
	}
	s.stopIdle()
	if err := s.pin.set(pin); err != nil {
		s.log().Error("unlock refused: the PIN cannot be held in locked memory", "error", err.Error())
		return deny(connect.CodeFailedPrecondition, reasonMemory, "")
	}
	// A PIN that the card did not accept is not held, on any path.
	accepted := false
	defer func() {
		if !accepted {
			s.pin.wipe()
		}
	}()
	if err := sess.card.Verify(pin, s.budget); err != nil {
		s.pin.wipe()
		var pe *piv.PINError
		if errors.As(err, &pe) {
			out := answered(partPINTries)
			out.TriesLeft = cardCalls{s: s}.triesAfter(method, sess, piv.RefPIN, pe.Retries)
			if pe.Retries == 0 {
				e := bare(s.refuse(ctx, method, connect.CodeFailedPrecondition, reasonBlocked, "pin"), out)
				e.uncompared = pe.NotCompared
				return e
			}
			s.log().Warn("unlock refused: the card did not accept the PIN", "retries", pe.Retries)
			return bare(s.refuse(ctx, method, connect.CodePermissionDenied, reasonPIN, "pin"), out)
		}
		// With no status word, or with one that does not say, nobody knows whether the card counted a try.
		out := answered()
		var ue *piv.UncertainError
		if errors.As(err, &ue) || piv.SW(err) == 0 {
			out = unknown(partPINTries)
		}
		return bare(s.cardFailed(ctx, method, err), out)
	}
	accepted, sess.verified = true, true
	s.hold, s.used = hold, s.d.now()
	if hold == keyv1alpha1.PinHold_PIN_HOLD_SESSION {
		s.armIdle()
	}
	s.log().Info("unlocked: the driver holds the PIN in locked memory", "hold", hold.String())
	return nil
}

// lockPIN wipes the PIN the driver holds and ends the card's verification of it (VERIFY with P1 FF, which spends no try).
func (s *Service) lockPIN(ctx context.Context) *CardError {
	release, refused := s.enter(ctx, "Lock")
	if refused != nil {
		return ended(ctx, bare(refused, notSent()))
	}
	defer release()
	s.lockLocked("Lock")
	if s.sess != nil {
		if err := s.sess.card.EndVerification(s.budget); err != nil {
			if lost(err) {
				s.drop("Lock", err)
			} else {
				return bare(s.cardFailed(ctx, "Lock", err), notSent())
			}
		} else {
			s.sess.verified = false
		}
	}
	s.log().Info("locked: the driver holds no PIN")
	return nil
}
