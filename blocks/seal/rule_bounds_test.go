package seal_test

// What one call costs beside items that do not open, what counts as an item that failed, and the answer to a target that is behind.

import (
	"context"
	"crypto/ecdh"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// The most that one Seal asks the key port about items that do not open.
const mostAsks = 32

// asked is how often the key port of the lab was asked to open something.
func (l *lab) asked() int64 { return l.keys.ecdhN.Load() + l.keys.root.decryptN.Load() }

// sealsAfter seals until a call succeeds, under generation want, and returns the number of calls. No call asks the key port more than
// mostAsks times about what does not open; the one that succeeds also opens its key.
func (n *labNode) sealsAfter(want uint32, most int) int {
	t := n.l.t
	t.Helper()
	for calls := 1; calls <= most; calls++ {
		before := n.l.asked()
		_, g, err := n.e.sealAt(conformance.PurposeSeal, ruleScope)
		cost := n.l.asked() - before
		if err == nil {
			if g != want || cost > mostAsks+2 {
				t.Fatalf("call %d: generation %d, %d asks", calls, g, cost)
			}
			return calls
		}
		n.want(err, waits)
		if cost > mostAsks {
			t.Fatalf("call %d asked the key port %d times", calls, cost)
		}
	}
	t.Fatalf("no seal in %d calls", most)
	return 0
}

// A line with many items that do not open costs each call a bounded number of asks, and each call goes on where the last one stopped.
func TestRuleTheCostOfACallBesideItemsThatDoNotOpen(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			l.good(1)
			l.junk(span(2, 1001)...)
			calls, want := l.node(0).sealsAfter(1, 100), 32
			if mode.name == "proven" {
				want = 63 // two asks for an item
			}
			if calls != want {
				t.Fatalf("sealed at call %d, want %d", calls, want)
			}
		})
	}
}

// With more such items than the memory holds, a call costs no more, and the memory stays at its bound.
func TestRuleTheCostOfACallBesideMoreItemsThanAreRemembered(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			l.good(1)
			l.junk(span(2, 301)...)
			n := l.node(0)
			n.e.block.KeepClosed(100)
			for call := range 30 {
				before := l.asked()
				_, _, err := n.e.sealAt(conformance.PurposeSeal, ruleScope)
				cost := l.asked() - before
				if err != nil {
					n.want(err, waits)
				}
				if cost > mostAsks+2 || n.e.block.ClosedCount() > 100 {
					t.Fatalf("call %d: %d asks, %d remembered", call, cost, n.e.block.ClosedCount())
				}
			}
		})
	}
}

// Numbers that another writer takes just before the block writes them count in the same budget.
func TestRuleTheCostOfACallThatLosesItsNumbers(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			of := l.junkOf()
			taken := int64(0) // the numbers that the other writer took
			// A make asks the key port itself: for its own wrap, or to prove the data key under the root. Those asks are not about items that
			// do not open.
			perMake := map[string]int64{"proven": 1, "under root": 1}[mode.name]
			hook := func(req *storev1alpha1.TransactRequest) {
				for _, p := range req.GetPuts() {
					rest, ok := strings.CutPrefix(string(p.GetKey()), l.prefix())
					if !ok {
						continue
					}
					number, _, _ := strings.Cut(rest, "/")
					g, err := strconv.ParseUint(number, 10, 32)
					if err != nil {
						continue
					}
					taken++
					l.items.put(of(uint32(g)))
				}
			}
			l.items.beforeTransact.Store(&hook)
			before := l.asked()
			if _, g, err := n.e.sealAt(conformance.PurposeSeal, ruleScope); err == nil {
				t.Fatalf("sealed under %d", g)
			}
			if cost := l.asked() - before - taken*perMake; cost <= 0 || cost > mostAsks {
				t.Fatalf("%d asks", cost)
			}
		})
	}
}

// With thousands of items that do not open, rotations put them aside, 16 in one call, and end at the answer of the rule: here that every
// number within reach is taken.
func TestRuleThousandsOfItemsThatDoNotOpen(t *testing.T) {
	const count = 4200
	for _, mode := range ruleModes[1:] {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			l.good(1)
			l.junk(span(2, count+1)...)
			n := l.node(0)
			for call := 1; ; call++ {
				_, err := n.rotate(0)
				if call == count/16+1 {
					n.want(err, noNumber)
					break
				}
				n.want(err, waits)
			}
			n.seals(1)
		})
	}
}

// changedWrap rewrites the wrap of generation g of a node.
func (w *world) changedWrap(n *node, g uint32, change func(*sealv1alpha1.DataKeyWrap)) []byte {
	w.t.Helper()
	m := &sealv1alpha1.DataKeyWrap{}
	if err := proto.Unmarshal(w.get(wrapName(g, n.b.Recipient())), m); err != nil {
		w.t.Fatal(err)
	}
	change(m)
	v, err := proto.Marshal(m)
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}

// An own wrap that cannot be decoded or is malformed has failed: a node that knows the line makes the next generation. One whose maker is
// only unknown has not: the node waits for it.
func TestRuleWhichOwnWrapsHaveFailed(t *testing.T) {
	cases := map[string]struct {
		change func(*sealv1alpha1.DataKeyWrap) // nil: bytes that are no wrap
		failed bool
	}{
		"no wrap":                {nil, true},
		"of another generation":  {func(m *sealv1alpha1.DataKeyWrap) { m.Generation++ }, true},
		"of another purpose":     {func(m *sealv1alpha1.DataKeyWrap) { m.Purpose = "other" }, true},
		"with a bad public key":  {func(m *sealv1alpha1.DataKeyWrap) { m.EphemeralPublic = []byte("x") }, true},
		"with no maker":          {func(m *sealv1alpha1.DataKeyWrap) { m.Maker = "" }, true},
		"of a maker not listed":  {func(m *sealv1alpha1.DataKeyWrap) { m.Maker = "another" }, false},
		"of another listed node": {func(m *sealv1alpha1.DataKeyWrap) { m.Recipient = "another" }, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			a := w.node(nil, 0)
			w.list = []*ecdh.PublicKey{a.b.WrappingKey()}
			a.seals(1)
			v := []byte("not a wrap")
			if c.change != nil {
				v = w.changedWrap(a, 1, c.change)
			}
			w.put(wrapName(1, a.b.Recipient()), v)
			a.b.Forget()
			g, err := a.rotate()
			switch {
			case c.failed && (err != nil || g != 2):
				t.Fatalf("rotate: %d, %v", g, err)
			case !c.failed && (connect.CodeOf(err) != connect.CodeUnavailable || reasonOf(err) != seal.ReasonWrap):
				t.Fatalf("rotate: %d, %v", g, err)
			}
		})
	}
}

// One read of a line reads the list of recipients once, however many makers it does not know.
func TestRuleOneReadOfTheRecipientsForARead(t *testing.T) {
	w := newWorld(t, true)
	a := w.node(nil, 0)
	w.list = []*ecdh.PublicKey{a.b.WrappingKey()}
	a.seals(1)
	for g := range uint32(5) {
		w.put(wrapName(g+1, a.b.Recipient()), w.changedWrap(a, 1, func(m *sealv1alpha1.DataKeyWrap) {
			m.Generation, m.Maker = g+1, fmt.Sprint("unknown", g)
		}))
	}
	fresh := w.node(a.keys, 0)
	before := w.asked.Load()
	if g, err := fresh.rotate(); err == nil {
		t.Fatalf("rotated to %d", g)
	}
	if n := w.asked.Load() - before; n != 1 {
		t.Fatalf("the list was read %d times", n)
	}
}

// A target below what the process has taken is behind it, also when the item of that generation is gone.
func TestRuleATargetBehindAGenerationThatIsGone(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			n.rotates(2, 0, 0)
			l.del(2)
			n.e.block.Forget()
			before := l.made()
			_, err := n.e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: ruleScope, Generation: 1}))
			n.want(err, holds)
			if l.made() != before {
				t.Fatal("something was made")
			}
		})
	}
}
