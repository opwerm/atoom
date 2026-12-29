package token

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"testing"
	"time"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
	"atoom.id/key/purpose"
)

// yesSeal answers that every blob is the pair of its kid.
type yesSeal struct {
	sealv1alpha1connect.SealServiceClient
}

func (yesSeal) CheckWrapped(context.Context, *connect.Request[sealv1alpha1.CheckWrappedRequest]) (*connect.Response[sealv1alpha1.CheckWrappedResponse], error) {
	return connect.NewResponse(&sealv1alpha1.CheckWrappedResponse{}), nil
}

// TestWhichPairMayBeAdopted: a server puts a first proof on a pair that is pre-published or active and holds its public key, and on no
// other, whatever the seal block would answer about the blob.
func TestWhichPairMayBeAdopted(t *testing.T) {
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
	now := time.Unix(1_800_000_000, 0)
	p := Purpose{Name: "p", Algorithm: purpose.ES256, Ring: &Ring{Wrapped: &Wrapped{}}}
	b := &Block{
		opts:    Options{Role: RoleServer, Entries: EntriesProven, Seal: yesSeal{}, Clock: func() time.Time { return now }},
		checked: map[[32]byte]bool{}, waits: map[[32]byte]*checkWait{},
	}
	pair := func(state tokenv1alpha1.KeyState, spki []byte) *tokenv1alpha1.RingKey {
		return &tokenv1alpha1.RingKey{
			Kid: pk.thumbprint(), Algorithm: purpose.ES256, Source: tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR, State: state,
			Generation: p.Ring.Wrapped.generationAt(now), SpkiDer: spki, WrappedBlob: []byte("blob"),
		}
	}
	for _, tc := range []struct {
		name string
		k    *tokenv1alpha1.RingKey
		want bool
	}{
		{"pre-published", pair(statePre, spki), true},
		{"active", pair(stateActive, spki), true},
		{"retiring", pair(stateRetiring, spki), false},
		{"dropped", pair(stateDropped, spki), false},
		{"no public key", pair(stateActive, nil), false},
	} {
		if ok, wait := b.adoptable(context.Background(), p, tc.k, nil); ok != tc.want || wait != nil {
			t.Errorf("%s: %v, %v", tc.name, ok, wait)
		}
	}
}
