package seal_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

func (p pair) checkRequest() *sealv1alpha1.CheckWrappedRequest {
	r := p.request("")
	return &sealv1alpha1.CheckWrappedRequest{
		Purpose: r.GetPurpose(), Scope: r.GetScope(), Domain: r.GetDomain(), Installation: r.GetInstallation(), Generation: r.GetGeneration(),
		Blob: r.GetBlob(), Kid: r.GetKid(), Algorithm: r.GetAlgorithm(),
	}
}

func (e *env) checkWrapped(req *sealv1alpha1.CheckWrappedRequest) error {
	_, err := e.client.CheckWrapped(context.Background(), connect.NewRequest(req))
	return err
}

// CheckWrapped opens the pair through the root and keeps nothing: each check is a Decrypt, and no pair is in the cache after it.
func TestCheckWrappedOpensThePairAndKeepsNothing(t *testing.T) {
	var asked []seal.Request
	rules := seal.RulesFunc(func(_ context.Context, r seal.Request) (seal.Decision, error) {
		asked = append(asked, r)
		return seal.Decision{}, nil
	})
	e := startW(t, setup{purposes: wrappedOnly(nil), rules: rules})
	p := e.mint(t, wsES256, "tenant-1", wGen)
	before := e.keys.root.decryptN.Load()
	for range 2 {
		if err := e.checkWrapped(p.checkRequest()); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.keys.root.decryptN.Load() - before; n != 2 {
		t.Fatalf("%d Decrypt calls for two checks, want 2", n)
	}
	if n := e.block.CachedPairs(); n != 0 {
		t.Fatalf("%d pairs cached after a check, want 0", n)
	}
	if len(asked) != 2 || asked[0].Op != seal.OpCheckWrapped || asked[0].KeyID != p.kid || asked[0].PairGeneration != wGen || len(asked[0].Content) != 0 {
		t.Fatalf("the rules were asked %+v", asked)
	}
}

func TestCheckWrappedRefusals(t *testing.T) {
	e := startW(t, setup{purposes: wrappedOnly(nil)})
	p := e.mint(t, wsES256, "tenant-1", wGen)
	other := e.mint(t, wsES256, "tenant-1", wGen)

	req := p.checkRequest()
	req.Kid = other.kid
	wantRefusal(t, "another kid", e.checkWrapped(req), connect.CodeFailedPrecondition, seal.ReasonKey, "kid")
	req = p.checkRequest()
	req.Scope = "tenant-2"
	wantRefusal(t, "another scope", e.checkWrapped(req), connect.CodeInvalidArgument, seal.ReasonBlob, "blob")
	req = p.checkRequest()
	req.Generation = wGen + 1
	wantRefusal(t, "another generation", e.checkWrapped(req), connect.CodeInvalidArgument, seal.ReasonBlob, "blob")
	req = p.checkRequest()
	req.Purpose = "undeclared"
	wantRefusal(t, "an undeclared purpose", e.checkWrapped(req), connect.CodeInvalidArgument, seal.ReasonPurpose, "purpose")

	if err := e.revokeWrapped(p.revokeRequest()); err != nil {
		t.Fatal(err)
	}
	before := e.keys.root.decryptN.Load()
	wantRefusal(t, "a revoked pair", e.checkWrapped(p.checkRequest()), connect.CodeFailedPrecondition, seal.ReasonRevoked, "kid")
	if e.keys.root.decryptN.Load() != before {
		t.Fatal("the root was asked for a revoked pair")
	}
}

// The window of a check begins one interval before the generation starts, so that a pair made ahead can be checked, and ends where the
// window of the generation ends.
func TestCheckWrappedWindow(t *testing.T) {
	e := startW(t, setup{purposes: wrappedOnly(nil)})
	for _, c := range []struct {
		name       string
		generation uint64
		ok         bool
	}{
		{"the current generation", wGen, true},
		{"the next one", wGen + 1, true},
		{"the one after", wGen + 2, false},
		{"an ended one", wGen - 2, false},
	} {
		p := e.mint(t, wsES256, "tenant-1", c.generation)
		err := e.checkWrapped(p.checkRequest())
		if c.ok {
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			continue
		}
		wantRefusal(t, c.name, err, connect.CodeFailedPrecondition, seal.ReasonGeneration, "generation")
	}
}
