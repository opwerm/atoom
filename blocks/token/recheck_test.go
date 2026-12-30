package token_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/blocks/token"
	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
	"atoom.id/common/refusal"
)

// refusingCheck is a seal block whose CheckWrapped answers that a blob does not open while refuse is on.
type refusingCheck struct {
	sealv1alpha1connect.SealServiceClient
	refuse atomic.Bool
}

func (s *refusingCheck) CheckWrapped(ctx context.Context, r *connect.Request[sealv1alpha1.CheckWrappedRequest]) (*connect.Response[sealv1alpha1.CheckWrappedResponse], error) {
	if s.refuse.Load() {
		return nil, refusal.New(connect.CodeInvalidArgument, "blob", "blob")
	}
	return s.SealServiceClient.CheckWrapped(ctx, r)
}

func TestAPairTheSealBlockRefusedIsAskedAboutAgain(t *testing.T) {
	e := newWrapped(t, nil)
	host, err := e.sealHost(e.serveRoot, []token.Purpose{e.purpose})
	if err != nil {
		t.Fatal(err)
	}
	s := &refusingCheck{SealServiceClient: host}
	s.refuse.Store(true)
	e.rewriteRing(func(st *tokenv1alpha1.RingState) { st.Keys[0].Proof = nil })
	srv, err := e.block(token.RoleServer, e.serveRoot, func(o *token.Options) { o.Seal = s })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.sign(srv); err == nil {
		t.Fatal("signed with a pair that the seal block refused")
	}
	// The operator puts right what made the blob not open; the server is not started again.
	s.refuse.Store(false)
	e.clock.add(5*time.Minute + time.Second)
	if _, err := e.sign(srv); err != nil {
		t.Fatalf("five minutes later: %v", err)
	}
}
