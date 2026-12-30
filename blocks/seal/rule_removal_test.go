package seal_test

// The order in which a node is removed (docs/seal-block.md, "Removing a recipient"), walked with wraps of the removed node appearing in
// the store between every two steps.

import (
	"context"
	"crypto/ecdh"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

type removal struct {
	w, apart *world
	a, b     *node
	gone     *node // the removed node, over a store of its own
	made     []uint32
	sealed   uint32 // the highest number that an instance has sealed under
}

// seals seals on a node and keeps the number.
func (r *removal) seals(n *node, want uint32) {
	r.w.t.Helper()
	n.seals(want)
	r.sealed = max(r.sealed, want)
}

func newRemoval(t *testing.T) *removal {
	t.Helper()
	w, apart := newWorld(t, true), newWorld(t, true)
	a, b, x := w.node(nil, 0), w.node(nil, 0), w.node(nil, 0)
	all := []*ecdh.PublicKey{a.b.WrappingKey(), b.b.WrappingKey(), x.b.WrappingKey()}
	w.list, apart.list = all, all
	a.seals(1)
	x.rotates(2)
	w.expire()
	a.seals(2)
	b.seals(2)
	return &removal{w: w, apart: apart, a: a, b: b, gone: apart.node(x.keys, 0)}
}

// appears makes generation g as the removed node would, and puts its wraps for the two others into their store.
func (r *removal) appears(g uint32) {
	r.w.t.Helper()
	if err := r.gone.b.Plant("t1", conformance.PurposeSeal, g); err != nil {
		r.w.t.Fatal(err)
	}
	for _, n := range []*node{r.a, r.b} {
		key := wrapName(g, n.b.Recipient())
		r.w.put(key, r.apart.get(key))
	}
	r.made = append(r.made, g)
	r.w.expire()
}

func (r *removal) restart(least uint32) {
	r.a, r.b = r.w.node(r.a.keys, least), r.w.node(r.b.keys, least)
}

func (r *removal) rotate() *sealv1alpha1.RotateResponse {
	r.w.t.Helper()
	res, err := r.a.b.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: "t1"}))
	if err != nil {
		r.w.t.Fatal(err)
	}
	return res.Msg
}

func TestRuleTheOrderInWhichANodeIsRemoved(t *testing.T) {
	r := newRemoval(t)
	removed := r.gone.b.WrappingKey()

	// 1. Its access ends; it moves from the recipients to the former makers.
	r.w.list, r.w.former = []*ecdh.PublicKey{r.a.b.WrappingKey(), r.b.b.WrappingKey()}, []*ecdh.PublicKey{removed}
	r.restart(0)
	r.sealed = 2
	r.seals(r.a, r.rotate().GetGeneration())
	r.appears(50)
	r.seals(r.a, 50)
	r.appears(2000) // far above: passed over, and never goes into the least generation
	// 2. Rewrap.
	r.a.rewrap(true)
	r.b.rewrap(true)
	r.appears(60)
	// 3. It leaves the former makers.
	r.w.former = nil
	r.restart(0)
	r.appears(100)
	// 4. The highest number that was sealed under goes into the least generation; then rotate until finished.
	r.restart(r.sealed)
	m := r.rotate()
	for !m.GetFinished() && m.GetAbove() != 0 {
		r.restart(m.GetAbove())
		m = r.rotate()
	}
	n := m.GetGeneration()
	r.appears(150)
	// 5. The number that was made goes into the least generation.
	r.restart(n)
	r.appears(200)

	for range 3 { // and after a restart, and after further rotations
		if !m.GetFinished() || slices.Contains(r.made, n) {
			t.Fatalf("generation %d", n)
		}
		r.a.seals(n)
		r.b.seals(n)
		r.restart(n)
		n = r.rotate().GetGeneration()
		r.w.expire()
	}
}

// The number that comes from the rotation of one scope goes into that scope's least generation: another scope stays where it is, also
// with a generation far above its current one that the same number for every scope would reach.
func TestRuleTheNumberOfOneScopeStaysInItsScope(t *testing.T) {
	r := newRemoval(t)
	under := func(n *node, scope string, want uint32) {
		t.Helper()
		envl, err := n.sealIn(scope)
		if err != nil {
			t.Fatalf("seal in %s: %v", scope, err)
		}
		if g := generation(t, envl); g != want {
			t.Fatalf("sealed in %s under %d, want %d", scope, g, want)
		}
	}
	// appears puts a generation that another instance made into the store of the two.
	appears := func(scope string, g uint32) {
		t.Helper()
		if err := r.gone.b.Plant(scope, conformance.PurposeSeal, g); err != nil {
			t.Fatal(err)
		}
		for _, n := range []*node{r.a, r.b} {
			key := strings.Replace(wrapName(g, n.b.Recipient()), "/t1/", "/"+scope+"/", 1)
			r.w.put(key, r.apart.get(key))
		}
		r.w.expire()
	}
	under(r.a, "t2", 1)
	appears("t2", 1500) // passed over in t2
	appears("t1", 1000)
	under(r.a, "t1", 1000)

	r.w.scopeFloor = map[string]uint32{"t1": 1000}
	r.restart(0)
	made := r.rotate().GetGeneration()
	r.w.scopeFloor = map[string]uint32{"t1": made}
	r.restart(0)
	for _, n := range []*node{r.a, r.b} {
		under(n, "t1", made)
		under(n, "t2", 1)
	}
}
