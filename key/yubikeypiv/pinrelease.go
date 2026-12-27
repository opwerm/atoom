package yubikeypiv

import (
	"context"
	"crypto/ecdsa"
	"net/http"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/key/pinrelease"
	"atoom.id/key/releaser"
)

// The PIN release between boards is the service atoom.key.pinrelease.v1alpha1, whose rules are in key/releaser, the same for every
// card driver. This file is the driver's card as the release sees it: s.mu is the lock of one step, the held PIN is the one that
// the administrator or a release delivered, and a released PIN goes to the card by the path of the admin socket's Unlock.

// ReleaseHandler returns the Connect handler of the PIN release service, to mount for the carrier alone. It is not part of Handler.
func (s *Service) ReleaseHandler(opts ...connect.HandlerOption) (string, http.Handler) {
	return s.release.Handler(opts...)
}

// releaseCard is the card as key/releaser takes it.
type releaseCard struct{ s *Service }

func (c releaseCard) Lock(context.Context, string) (releaser.Locked, *connect.Error) {
	c.s.mu.Lock()
	return lockedCard(c), nil
}

// lockedCard is the card while s.mu is held.
type lockedCard struct{ s *Service }

func (c lockedCard) PINHeld() bool { return c.s.pin.held() }

// CanRelease: this driver holds a PIN until it is locked again, so a held PIN is one it can release.
func (c lockedCard) CanRelease() bool { return c.s.pin.held() }

func (c lockedCard) WithPIN(use func([]byte)) bool {
	pin, ok := c.s.pin.get()
	if !ok {
		return false
	}
	defer clear(pin)
	use(pin)
	return true
}

func (c lockedCard) Sign(ctx context.Context, method string, text []byte) ([]byte, *connect.Error) {
	return c.s.signPinText(ctx, method, text)
}

func (c lockedCard) TryPIN(ctx context.Context, method string, pin []byte) (bool, *connect.Error) {
	sent, cerr := c.s.unlockHeld(ctx, method, pin)
	if cerr == nil {
		return false, nil
	}
	reason, _ := refusal.Reason(cerr)
	// A PIN that went to the card and was not taken stops the release, also when the card did not answer: it may have counted a try.
	return sent || reason == reasonBlocked, cerr
}

func (c lockedCard) Release() { c.s.mu.Unlock() }

// signPinText signs a text of the release with the pin-release key, slot 87, which needs no PIN. The caller holds mu.
func (s *Service) signPinText(ctx context.Context, method string, text []byte) ([]byte, *connect.Error) {
	k, ok := s.keys[pinrelease.PurposePinRelease]
	if !ok {
		return nil, s.refuse(ctx, method, connect.CodeNotFound, reasonAbsent, "")
	}
	digest := pinrelease.Digest(text)
	sig, err := s.card.Sign(k.slot, k.pub, k.spec.PIN, s.pinSource, digest)
	if err != nil {
		return nil, s.failed(ctx, method, err)
	}
	if !ecdsa.VerifyASN1(k.pub, digest, sig) {
		s.log().Error("the card's pin-release signature does not verify with its public key")
		return nil, s.refuse(ctx, method, connect.CodeInternal, reasonStore, "")
	}
	return sig, nil
}
