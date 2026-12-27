package software

import (
	"context"

	"connectrpc.com/connect"

	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
)

// A software store has no PIN and is never locked, so it does not serve the PIN release (atoom.key.pinrelease.v1alpha1): a call to
// it is answered "unimplemented" with no Refusal detail. It attests nothing either (Capabilities says attests false), and the two
// calls of the key port about attestations refuse.
const reasonNoAttestation = "no_attestation"

// Attest refuses: a software key has no attestation.
func (s *Service) Attest(ctx context.Context, _ *connect.Request[keyv1alpha1.AttestRequest]) (*connect.Response[keyv1alpha1.AttestResponse], error) {
	return nil, s.refuse(ctx, "Attest", connect.CodeFailedPrecondition, reasonNoAttestation, "")
}

// VerifyAttestation refuses: the software store holds no attestation anchors.
func (s *Service) VerifyAttestation(ctx context.Context, _ *connect.Request[keyv1alpha1.VerifyAttestationRequest]) (*connect.Response[keyv1alpha1.VerifyAttestationResponse], error) {
	return nil, s.refuse(ctx, "VerifyAttestation", connect.CodeFailedPrecondition, reasonNoAttestation, "")
}
