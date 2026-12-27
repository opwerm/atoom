package yubikey

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"net/http"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pinrelease"
	"atoom.id/key/releaser"
	"atoom.id/key/yubikey/internal/piv"
)

// The PIN release between boards is the service atoom.key.pinrelease.v1alpha1, whose rules are in key/releaser, the same for every
// card driver. This file is the driver's card as the release sees it: the card token is the lock of one step, a PIN is released only
// while it is held for the session, and a released PIN goes to the card by the path of Unlock, held for the session.

// ReleaseHandler returns the Connect handler of the PIN release service, to mount for the carrier alone. It is not part of Handler.
func (s *Service) ReleaseHandler(opts ...connect.HandlerOption) (string, http.Handler) {
	return s.release.Handler(opts...)
}

// checkRelease holds the options to what the PIN release needs when it is on (PeerKeys): the host's rule, a state directory, the
// names of the board and the pin-release key in the declaration.
func checkRelease(opts Options, plan []entry) error {
	if opts.PeerKeys == nil {
		return nil
	}
	if opts.Allow == nil {
		return releaser.ErrNoAllow
	}
	var problems []string
	if opts.StateDir == "" {
		problems = append(problems, "options.state_dir: the PIN release needs one, for the stop after a refused PIN")
	}
	if opts.Node == "" {
		problems = append(problems, "options.node: the PIN release needs the name of this board")
	}
	if opts.Group == "" {
		problems = append(problems, "options.group: the PIN release needs the name of the group of boards")
	}
	declared := false
	for i, e := range plan {
		declared = declared || e.purpose == purposePinRelease
		if e.pin == piv.PINAlways && !e.needsTouch() {
			// A released PIN is held for the session, which unlockPIN refuses for such a key.
			problems = append(problems, fmt.Sprintf("purposes[%d]: a key with the PIN policy always and the touch policy never "+
				"does not let a PIN be held for the session, so the PIN release cannot be on", i))
		}
	}
	if !declared {
		problems = append(problems, "purposes: the PIN release needs the purpose "+purposePinRelease)
	}
	if len(problems) > 0 {
		return &Problems{List: problems}
	}
	return nil
}

// releaseCard is the card as key/releaser takes it.
type releaseCard struct{ s *Service }

func (c releaseCard) Lock(ctx context.Context, method string) (releaser.Locked, *connect.Error) {
	release, cerr := c.s.enter(ctx, method)
	if cerr != nil {
		return nil, cerr
	}
	return lockedCard{s: c.s, release: release}, nil
}

// lockedCard is the card while its token is held.
type lockedCard struct {
	s       *Service
	release func()
}

func (c lockedCard) PINHeld() bool {
	c.s.expirePIN()
	return c.s.pin.held()
}

// CanRelease: only a PIN that a person, or a release, gave for the session. A PIN for one operation is not the carrier's to pass on.
func (c lockedCard) CanRelease() bool {
	c.s.expirePIN()
	return c.s.hold == keyv1alpha1.PinHold_PIN_HOLD_SESSION && c.s.pin.held()
}

// WithPIN gives the PIN held for the session to use. A release is no operation of the person's: the idle time is not extended.
func (c lockedCard) WithPIN(use func([]byte)) bool {
	if !c.CanRelease() {
		return false
	}
	pin, ok := c.s.pin.get()
	if !ok {
		return false
	}
	defer clear(pin)
	use(pin)
	return true
}

// Sign signs a text of the release with the pin-release key, which needs no PIN and no touch.
func (c lockedCard) Sign(ctx context.Context, method string, text []byte) ([]byte, *connect.Error) {
	s := c.s
	sess, cerr := s.session(ctx, method)
	if cerr != nil {
		return nil, cerr
	}
	k, cerr := s.keyOf(ctx, method, sess, purposePinRelease)
	if cerr != nil {
		return nil, cerr
	}
	if k == nil {
		return nil, s.refuse(ctx, method, connect.CodeNotFound, reasonAbsent, "")
	}
	digest := pinrelease.Digest(text)
	sig, err := sess.card.Sign(k.slot, k.cardAlg, digest, s.budget)
	if err != nil {
		return nil, s.cardFailed(ctx, method, err)
	}
	if !ecdsa.VerifyASN1(k.pub, digest, sig) {
		s.log().Error("the card's pin-release signature does not verify with its public key")
		return nil, s.refuse(ctx, method, connect.CodeInternal, reasonStore, "")
	}
	return sig, nil
}

// TryPIN gives a released PIN to the card by the path of Unlock, for the session.
func (c lockedCard) TryPIN(ctx context.Context, method string, pin []byte) (bool, *connect.Error) {
	s := c.s
	if len(pin) < pinMin || len(pin) > pinMax {
		return false, s.refuse(ctx, method, connect.CodeInvalidArgument, reasonPIN, "pin")
	}
	sess, refused := s.session(ctx, method)
	if refused != nil {
		return false, refused
	}
	cerr := s.unlockSession(ctx, method, sess, pin, keyv1alpha1.PinHold_PIN_HOLD_SESSION)
	if cerr == nil {
		return false, nil
	}
	// A try that the card counted, or may have counted, stops the release, as a blocked PIN does.
	return cerr.MayHaveSpentTry() || cerr.Reason() == reasonBlocked, cerr.wire
}

func (c lockedCard) Release() { c.release() }
