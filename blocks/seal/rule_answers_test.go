package seal_test

// What a rotation answers, which numbers it takes, and what a call says when the item of the current generation stops opening.

import (
	"context"
	"crypto/ecdh"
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

// markName is where the mark of generation g of the line is.
func (l *lab) markName(g uint32) string {
	kind := "mark2"
	switch {
	case l.mode.underRoot:
		kind = "rootmark"
	case l.mode.wraps == seal.WrapsFirstForm:
		kind = "mark"
	}
	return "seal/" + kind + "/" + ruleScope + "/" + conformance.PurposeSeal + "/" + strconv.FormatUint(uint64(g), 10)
}

// mark puts marks at the numbers, with or without an item there.
func (l *lab) mark(gs ...uint32) {
	l.t.Helper()
	v, err := proto.Marshal(&sealv1alpha1.GenerationMark{Compromised: true})
	if err != nil {
		l.t.Fatal(err)
	}
	for _, g := range gs {
		l.items.put(l.markName(g), v)
	}
}

// onWrite runs f with the number of each item of a data key of the line that is about to be written.
func (l *lab) onWrite(f func(g uint32)) {
	hook := func(req *storev1alpha1.TransactRequest) {
		for _, p := range req.GetPuts() {
			rest, ok := strings.CutPrefix(string(p.GetKey()), l.prefix())
			if !ok {
				continue
			}
			number, _, _ := strings.Cut(rest, "/")
			if g, err := strconv.ParseUint(number, 10, 32); err == nil {
				f(uint32(g))
			}
		}
	}
	l.items.beforeTransact.Store(&hook)
}

func (n *labNode) markCompromised(g uint32) (*sealv1alpha1.MarkCompromisedResponse, error) {
	res, err := n.e.client.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{
		Purpose: conformance.PurposeSeal, Scope: ruleScope, Generation: g,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// When the store fails after the make, neither answer says finished.
func TestRuleNotFinishedWhenWhatStandsAboveIsNotRead(t *testing.T) {
	marks := "mark"
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			l.onWrite(func(uint32) { l.items.failQuery.Store(&marks) })
			r, err := n.rotate(0)
			if err != nil || r.GetGeneration() != 2 || r.GetFinished() || r.GetAbove() != 0 {
				t.Fatalf("rotate: %v, %v", r, err)
			}
			l.items.failQuery.Store(nil)
			m, err := n.markCompromised(2)
			if err != nil || m.GetGeneration() != 3 || m.GetFinished() || m.GetAbove() != 0 {
				t.Fatalf("mark: %v, %v", m, err)
			}
			// A mark below the current generation, with the store failing from the write of the mark on.
			l.items.failQuery.Store(nil)
			hook := func(*storev1alpha1.TransactRequest) { l.items.failQuery.Store(&marks) }
			l.items.beforeTransact.Store(&hook)
			m, err = n.markCompromised(1)
			if err != nil || m.GetGeneration() != 3 || m.GetFinished() {
				t.Fatalf("mark below: %v, %v", m, err)
			}
		})
	}
}

// A mark takes its number: a rotation does not make a key there, however many there are, and a mark above makes it not finished.
func TestRuleMarkedNumbers(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			l.mark(span(2, 20)...)
			n.rotates(21, 0, 0)
			l.mark(25)
			n.rotates(22, 25, 0)
		})
	}
}

// The generation asked for is the current one and has a mark: the answer does not say finished, and a rotation with no number ends it.
func TestRuleATargetThatIsMarked(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			l.node(0).seals(1)
			l.mark(1)
			n := l.node(0)
			r, err := n.rotate(1)
			if err != nil || r.GetGeneration() != 1 || r.GetFinished() || r.GetAbove() != 0 {
				t.Fatalf("rotate: %v, %v", r, err)
			}
			n.rotates(2, 0, 0)
			n.seals(2)
		})
	}
}

// At the seal limit the block does not rotate for a generation that is missing: that is the host's to do.
func TestRuleNoRotationByItselfForAMissingGeneration(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.start(setup{limit: 2, reserve: 1})
			n.seals(1)
			n.rotates(2, 0, 0)
			n.seals(2)
			n.seals(2)
			l.del(2)
			made := l.made()
			n.sealRefused(needsRotation)
			if l.made() != made {
				t.Fatal("the block rotated by itself")
			}
		})
	}
}

// A rotation that loses 16 numbers to another writer goes on to the next.
func TestRuleARotationThatLosesSixteenNumbers(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			of, lost := l.junkOf(), 0
			l.onWrite(func(g uint32) {
				if lost < 16 {
					lost++
					l.items.put(of(g))
				}
			})
			r, err := n.rotate(0)
			if err != nil || r.GetGeneration() != 18 {
				t.Fatalf("rotate: %v, %v", r, err)
			}
		})
	}
}

// spoil changes the items of generation g of a purpose so that they look right and do not open.
func (l *lab) spoil(purpose string, g uint32) {
	l.t.Helper()
	prefix := strings.Replace(l.prefix(), "/"+conformance.PurposeSeal+"/", "/"+purpose+"/", 1) + strconv.FormatUint(uint64(g), 10)
	keys := l.items.keysWith(prefix)
	if len(keys) == 0 {
		l.t.Fatalf("no item at %s", prefix)
	}
	for _, k := range keys {
		var m proto.Message
		var last func() []byte
		if l.mode.underRoot {
			item := &sealv1alpha1.RootDataKey{}
			m, last = item, func() []byte { return item.Blob }
		} else {
			item := &sealv1alpha1.DataKeyWrap{}
			m, last = item, func() []byte { return item.WrappedKey }
		}
		if err := proto.Unmarshal(l.items.value(k), m); err != nil {
			l.t.Fatal(err)
		}
		b := last()
		b[len(b)-1] ^= 1
		v, err := proto.Marshal(m)
		if err != nil {
			l.t.Fatal(err)
		}
		l.items.put(k, v)
	}
}

// The item of the current generation stops opening while its number is cached: a seal and a hash wait for a rotation, in every form.
func TestRuleTheCachedCurrentGenerationStopsOpening(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			mac := func() error {
				_, err := n.e.client.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: conformance.PurposeMac, Scope: ruleScope, Label: "l", Input: []byte("v")}))
				return err
			}
			for _, purpose := range []string{conformance.PurposeSeal, conformance.PurposeMac} {
				if purpose == conformance.PurposeSeal {
					n.seals(1)
				} else if err := mac(); err != nil {
					t.Fatal(err)
				}
				if _, err := n.e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: purpose, Scope: ruleScope})); err != nil {
					t.Fatal(err)
				}
			}
			n.seals(2)
			if err := mac(); err != nil {
				t.Fatal(err)
			}
			for _, purpose := range []string{conformance.PurposeSeal, conformance.PurposeMac} {
				l.spoil(purpose, 2)
				if mode.underRoot {
					n.e.block.DropCachedKey(ruleScope, purpose, 2)
				}
			}
			if !mode.underRoot {
				if _, err := n.e.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{})); err != nil {
					t.Fatal(err)
				}
			}
			n.sealRefused(needsRotation)
			n.want(mac(), needsRotation)
		})
	}
}

// The item of the current generation is written over and its key leaves the cache: the seal asks for a rotation.
func TestRuleTheCachedCurrentGenerationIsWrittenOver(t *testing.T) {
	for _, mode := range ruleModes {
		for name, change := range map[string]func(*sealv1alpha1.DataKeyWrap){
			"bytes that do not decode": nil,
			"a bad ephemeral key":      func(w *sealv1alpha1.DataKeyWrap) { w.EphemeralPublic = []byte("x") },
			"another generation":       func(w *sealv1alpha1.DataKeyWrap) { w.Generation = 7 },
		} {
			if mode.underRoot && change != nil {
				continue // a data key under the root has one form of its own
			}
			t.Run(mode.name+" "+name, func(t *testing.T) {
				l := newLab(t, mode)
				n := l.node(0)
				n.seals(1)
				n.rotates(2, 0, 0)
				n.seals(2)
				for _, k := range l.keysOf(2) {
					v := []byte("no item")
					if change != nil {
						w := &sealv1alpha1.DataKeyWrap{}
						if err := proto.Unmarshal(l.items.value(k), w); err != nil {
							t.Fatal(err)
						}
						change(w)
						var err error
						if v, err = proto.Marshal(w); err != nil {
							t.Fatal(err)
						}
					}
					l.items.put(k, v)
				}
				n.e.block.DropCachedKey(ruleScope, conformance.PurposeSeal, 2)
				n.sealRefused(needsRotation)
			})
		}
	}
}

// The number asked for is the current one, beside more items than one rotation tries, also with every number within reach taken: the calls
// say to wait until the reading is at its end, and then answer that number. A rotation that names none says that there is no number.
func TestRuleATargetBesideManyItems(t *testing.T) {
	for _, mode := range ruleModes {
		for name, top := range map[string]uint32{"some numbers taken": 42, "every number within reach taken": 1026} {
			t.Run(mode.name+" "+name, func(t *testing.T) {
				l := newLab(t, mode)
				n := l.node(0)
				n.seals(1)
				n.rotates(2, 0, 0)
				l.junk(span(3, top)...)
				if top == 1026 {
					n.rotateRefused(noNumber)
				}
				for calls := 0; ; calls++ {
					r, err := n.rotate(2)
					if err == nil {
						if r.GetGeneration() != 2 || calls == 0 {
							t.Fatalf("after %d calls: %v", calls, r)
						}
						return
					}
					n.want(err, waits)
					if calls > 80 {
						t.Fatal("never")
					}
				}
			})
		}
	}
}

// A rotation that the block makes at the seal limit leaves a number above the one it made: seals go under the made one while the cache
// lasts and under the named one after it, unless a Rotate comes first.
func TestRuleTheSealLimitBesideANumberAbove(t *testing.T) {
	for name, act := range map[string]bool{"nobody acts": false, "a rotation before the cache ends": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			w.limit = 2
			a, other := w.node(nil, 0), w.node(nil, 0)
			w.list = []*ecdh.PublicKey{a.b.WrappingKey(), other.b.WrappingKey()}
			a.seals(1)
			// Too far above 1 to be used, and within 1024 of the number that the limit makes.
			if err := other.b.Plant("t1", conformance.PurposeSeal, 1026); err != nil {
				t.Fatal(err)
			}
			a.seals(1)
			a.seals(2)
			if a.warned(seal.WarningUnfinished) != 1 {
				t.Fatalf("warnings: %v", a.warnings)
			}
			a.seals(2)
			next := uint32(1026)
			if act {
				res, err := a.b.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: "t1"}))
				if err != nil {
					t.Fatal(err)
				}
				if next = res.Msg.GetGeneration(); next != 1027 {
					t.Fatalf("rotate: %v", res.Msg)
				}
			}
			w.expire()
			a.seals(next)
		})
	}
}
