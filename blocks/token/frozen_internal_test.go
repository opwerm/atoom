package token

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
	"atoom.id/common/age/agetest"
	"atoom.id/common/refusal"
	"atoom.id/key/purpose"
)

// countSeal counts the questions it is asked. It hashes anything, says of every blob that it is not the pair, and has no start to tell.
type countSeal struct {
	sealv1alpha1connect.SealServiceClient
	macs, checks, starts int
}

func (s *countSeal) Mac(context.Context, *connect.Request[sealv1alpha1.MacRequest]) (*connect.Response[sealv1alpha1.MacResponse], error) {
	s.macs++
	return connect.NewResponse(&sealv1alpha1.MacResponse{Mac: make([]byte, proofLen), ProvenWraps: true}), nil
}

func (s *countSeal) CheckWrapped(context.Context, *connect.Request[sealv1alpha1.CheckWrappedRequest]) (*connect.Response[sealv1alpha1.CheckWrappedResponse], error) {
	s.checks++
	return nil, refusal.New(connect.CodeInvalidArgument, seal.ReasonBlob, "blob")
}

func (s *countSeal) Capabilities(context.Context, *connect.Request[sealv1alpha1.CapabilitiesRequest]) (*connect.Response[sealv1alpha1.CapabilitiesResponse], error) {
	s.starts++
	return nil, connect.NewError(connect.CodeUnavailable, errors.New("away"))
}

// after is what the clock of a block reads after it first asked, for a memory of ttl: whether it asks again then.
func after(base time.Time, ttl time.Duration) map[string]struct {
	now   time.Time
	again bool
} {
	return map[string]struct {
		now   time.Time
		again bool
	}{
		"inside its time":    {base.Add(ttl - time.Millisecond), false},
		"at its end":         {base.Add(ttl), true},
		"frozen":             {agetest.Step(base, ttl+time.Minute), true},
		"the clock set back": {agetest.Step(base, -time.Hour), true},
	}
}

func clocked(seal *countSeal, now *time.Time, p Purpose) *Block {
	return &Block{
		opts: Options{
			Role: RoleServer, Entries: EntriesProven, Seal: seal, Clock: func() time.Time { return *now },
			Purposes: []Purpose{p},
		},
		macs: map[[32]byte][]byte{}, checked: map[[32]byte]bool{}, waits: map[[32]byte]*checkWait{}, told: map[toldEntry]struct{}{},
	}
}

func TestWhatTheBlockRemembersEndsByEitherClock(t *testing.T) {
	base := time.Now()
	p := Purpose{Name: "p", Algorithm: purpose.ES256, Ring: &Ring{Wrapped: &Wrapped{}}}
	ctx := context.Background()

	for name, tc := range after(base, macsTTL) {
		seal, now := &countSeal{}, base
		b := clocked(seal, &now, p)
		for _, at := range []time.Time{base, tc.now} {
			now = at
			if _, err := b.mac(ctx, p, []byte("in"), false); err != nil {
				t.Fatal(err)
			}
		}
		if got := seal.macs == 2; got != tc.again {
			t.Errorf("a keyed hash, %s: asked %d times", name, seal.macs)
		}
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := parsePublic(purpose.ES256, spki)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range after(base, noPairTTL) {
		seal, now := &countSeal{}, base
		b := clocked(seal, &now, p)
		for _, at := range []time.Time{base, tc.now} {
			now = at
			k := &tokenv1alpha1.RingKey{
				Kid: pk.thumbprint(), Algorithm: purpose.ES256, Source: tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR,
				// The generation of the first question, whose window is still open at the second.
				State: stateActive, Generation: p.Ring.Wrapped.generationAt(base), SpkiDer: spki, WrappedBlob: []byte("blob"),
			}
			if ok, wait := b.checkPair(ctx, p, k); ok || wait != nil {
				t.Fatalf("%v, %v", ok, wait)
			}
		}
		if got := seal.checks == 2; got != tc.again {
			t.Errorf("a blob that is not the pair, %s: asked %d times", name, seal.checks)
		}
	}

	for name, tc := range after(base, toldTTL) {
		now := base
		b := clocked(&countSeal{}, &now, p)
		told := 0
		b.opts.Observe = func(context.Context, Event) { told++ }
		for _, at := range []time.Time{base, tc.now} {
			now = at
			b.reportUntrusted(ctx, OpReconcile, p, &tokenv1alpha1.RingKey{Kid: "k", State: stateActive})
		}
		if got := told == 2; got != tc.again {
			t.Errorf("an entry put aside, %s: told %d times", name, told)
		}
	}

	for name, tc := range after(base, SealStartEvery) {
		seal, now := &countSeal{}, base
		b := clocked(seal, &now, p)
		for _, at := range []time.Time{base, tc.now} {
			now = at
			b.askSealStart(ctx)
		}
		if got := seal.starts == 2; got != tc.again {
			t.Errorf("the start of the seal block, %s: asked %d times", name, seal.starts)
		}
	}
}
