package yubikey

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/yubikey/internal/piv"
)

// ReadUnacceptedAttestation reads the attestation of a key that the driver does not serve, for a host that judges it by a rule of its own.
// It runs the driver's own check again, to name the part that fails, and hands out the certificates as the card gave them. It only reads:
// GET METADATA and ATTEST, with no secret. Nothing that the driver serves or holds changes, whatever the check says now.
func (c cardService) ReadUnacceptedAttestation(ctx context.Context, req *connect.Request[cardv1alpha1.ReadUnacceptedAttestationRequest]) (*connect.Response[cardv1alpha1.ReadUnacceptedAttestationResponse], error) {
	const verb = "ReadUnacceptedAttestation"
	s, word := c.s, req.Msg.GetSlot()
	if cerr := c.allow(ctx, CardCall{Verb: verb, Slot: word}); cerr != nil {
		return nil, cerr
	}
	slot, ok := parseSlot(word)
	var e entry
	if ok {
		e, ok = s.planAt(slot)
	}
	if !ok {
		return nil, c.deny(ctx, verb, connect.CodeInvalidArgument, reasonSlot, "slot")
	}
	sess, release, cerr := c.take(ctx, verb)
	if cerr != nil {
		return nil, cerr
	}
	defer release()
	if _, served := s.keys[e.purpose]; served {
		// KeyStoreService.Attest gives the attestation of a served key, and this call gives none that could be mistaken for it.
		return nil, c.deny(ctx, verb, connect.CodeFailedPrecondition, reasonServed, "slot")
	}
	var der []byte
	_, err := s.adoptSeeing(sess, s.signer, e, &der)
	switch {
	case errors.Is(err, piv.ErrNoKey):
		return nil, c.deny(ctx, verb, connect.CodeNotFound, reasonAbsent, "slot")
	case lost(err):
		return nil, c.failed(ctx, verb, err, notSent())
	}
	failure := failureOf(err)
	if failure == cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_STATEMENT && der == nil {
		// The metadata of the slot already refused the key, so the card was not asked for a certificate yet.
		der, err = sess.card.Attest(slot, s.budget)
		if err != nil {
			if piv.SW(err) == 0 {
				return nil, c.failed(ctx, verb, err, notSent())
			}
			der = nil // the card makes none, as for an imported key
		}
	}
	s.log().Warn("an attestation that the driver does not accept is read", "method", verb, "slot", e.slotName(), "failure", failure.String())
	return connect.NewResponse(&cardv1alpha1.ReadUnacceptedAttestationResponse{
		UnacceptedAttestation: der, UnacceptedAttestationSigner: s.signer, Failure: failure}), nil
}

// failureOf is the part of the check of a key that an error of adopt names.
func failureOf(err error) cardv1alpha1.AttestationFailure {
	if err == nil {
		return cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_NONE_NOW
	}
	var word refused
	if !errors.As(err, &word) {
		// The card did not give the metadata or the certificate, or answered it with a status word.
		return cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_UNREADABLE
	}
	// The first word of a refusal names the check (refused).
	switch check, _, _ := strings.Cut(string(word), ":"); check {
	case "chain", "clock":
		return cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_CHAIN
	case "certificate":
		return cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_UNREADABLE
	}
	return cardv1alpha1.AttestationFailure_ATTESTATION_FAILURE_STATEMENT
}

// planAt is the declared purpose of a slot.
func (s *Service) planAt(slot byte) (entry, bool) {
	for _, e := range s.plan {
		if e.slot == slot {
			return e, true
		}
	}
	return entry{}, false
}
