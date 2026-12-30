package seal_test

// The cases of "which generation of a data key is the current one" (docs/seal-block.md, record 0100), one table run in each form that a
// block keeps its data keys in. A case's number is in the name of its test.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/common/call"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/socket"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

const ruleScope = "s"

type ruleMode struct {
	name      string
	wraps     seal.WrapForm
	underRoot bool
}

var ruleModes = []ruleMode{
	{name: "first form", wraps: seal.WrapsFirstForm},
	{name: "proven", wraps: seal.WrapsProven},
	{name: "under root", underRoot: true},
}

// lab is one store and one key port, and the nodes started over them. The nodes are processes of one installation.
type lab struct {
	t     *testing.T
	mode  ruleMode
	items *fakeItems
	keys  *fakeKeys
}

type labNode struct {
	l *lab
	e *env

	mu     sync.Mutex
	events []seal.Event
}

func newLab(t *testing.T, mode ruleMode) *lab {
	l := &lab{t: t, mode: mode, items: newFakeItems()}
	l.keys = l.start(setup{}).e.keys
	return l
}

func (l *lab) start(s setup) *labNode {
	l.t.Helper()
	n := &labNode{l: l}
	s.items, s.keys, s.wraps, s.underRoot = l.items, l.keys, l.mode.wraps, l.mode.underRoot
	s.observe = func(_ context.Context, ev seal.Event) {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.events = append(n.events, ev)
	}
	n.e = start(l.t, s)
	return n
}

// node starts a process whose options name a least generation, or none with 0.
func (l *lab) node(least uint32) *labNode {
	l.t.Helper()
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == conformance.PurposeSeal {
			purposes[i].MinGeneration = least
		}
	}
	return l.start(setup{purposes: purposes})
}

// newBlock starts a block whose seal purpose has the least generations of p, and returns what New says.
func (l *lab) newBlock(p seal.Purpose) error {
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == conformance.PurposeSeal {
			purposes[i].MinGeneration, purposes[i].ScopeMinGeneration = p.MinGeneration, p.ScopeMinGeneration
		}
	}
	khc, kstop := socket.InProcess(keyv1alpha1connect.NewKeyStoreServiceHandler(l.keys))
	l.t.Cleanup(kstop)
	ihc, istop := socket.InProcess(storev1alpha1connect.NewItemServiceHandler(l.items))
	l.t.Cleanup(istop)
	o := seal.Options{
		Keys:     keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items:    storev1alpha1connect.NewItemServiceClient(ihc, "http://store", call.ClientOptions()...),
		Purposes: purposes, Rules: conformance.Rules(), Installation: "test", Wraps: l.mode.wraps,
		SealsPerGeneration: conformance.SealsPerGeneration, SealReservation: conformance.SealReservation,
	}
	if l.mode.underRoot {
		o.DataKeys = seal.DataKeysUnderRoot
	}
	b, err := seal.New(context.Background(), o)
	if err == nil {
		b.Close()
	}
	return err
}

// prefix is where the items of the line are.
func (l *lab) prefix() string {
	switch {
	case l.mode.underRoot:
		return "seal/rootkey/" + ruleScope + "/" + conformance.PurposeSeal + "/"
	case l.mode.wraps == seal.WrapsFirstForm:
		return "seal/wrap/" + ruleScope + "/" + conformance.PurposeSeal + "/"
	}
	return "seal/wrap2/" + ruleScope + "/" + conformance.PurposeSeal + "/"
}

// keysOf returns the keys of the items of a generation.
func (l *lab) keysOf(g uint32) []string {
	name := l.prefix() + strconv.FormatUint(uint64(g), 10)
	if l.mode.underRoot {
		if l.items.value(name) == nil {
			return nil
		}
		return []string{name}
	}
	return l.items.keysWith(name + "/")
}

// good makes generations as a node would, for every node of the lab, whatever is below them.
func (l *lab) good(gs ...uint32) {
	l.t.Helper()
	planter := l.node(0)
	for _, g := range gs {
		if err := planter.e.block.Plant(ruleScope, conformance.PurposeSeal, g); err != nil {
			l.t.Fatalf("plant %d: %v", g, err)
		}
	}
}

// junkOf is what an item that looks right and does not open holds, for generation g, and the key to put it at.
func (l *lab) junkOf() func(g uint32) (string, []byte) {
	l.t.Helper()
	if l.mode.underRoot {
		v := junk(l.t)
		return func(g uint32) (string, []byte) { return l.prefix() + strconv.FormatUint(uint64(g), 10), v }
	}
	other := newLab(l.t, l.mode)
	other.keys = l.keys
	other.good(1)
	name := other.keysOf(1)[0]
	recipient := name[strings.LastIndex(name, "/")+1:]
	template := &sealv1alpha1.DataKeyWrap{}
	if err := proto.Unmarshal(other.items.value(name), template); err != nil {
		l.t.Fatal(err)
	}
	template.WrappedKey[len(template.WrappedKey)-1] ^= 1
	return func(g uint32) (string, []byte) {
		w := proto.CloneOf(template)
		w.Generation = g
		v, err := proto.Marshal(w)
		if err != nil {
			l.t.Fatal(err)
		}
		return l.prefix() + strconv.FormatUint(uint64(g), 10) + "/" + recipient, v
	}
}

// junk puts items that do not open at the generations.
func (l *lab) junk(gs ...uint32) {
	l.t.Helper()
	of := l.junkOf()
	for _, g := range gs {
		l.items.put(of(g))
	}
}

func span(from, to uint32) []uint32 {
	var out []uint32
	for g := from; g <= to; g++ {
		out = append(out, g)
	}
	return out
}

// withoutWrap makes a good generation that has no wrap for the nodes of the lab: its wrap is another recipient's. The function it returns
// gives the wrap back.
func (l *lab) withoutWrap(g uint32) func() {
	l.t.Helper()
	l.good(g)
	stranger := newLab(l.t, l.mode)
	stranger.good(1)
	name := stranger.keysOf(1)[0]
	recipient := name[strings.LastIndex(name, "/")+1:]
	back := l.del(g)
	for _, v := range back {
		l.items.put(l.prefix()+strconv.FormatUint(uint64(g), 10)+"/"+recipient, v)
	}
	return func() { l.restore(back) }
}

// del takes the items of a generation away and returns them.
func (l *lab) del(gs ...uint32) map[string][]byte {
	l.t.Helper()
	out := map[string][]byte{}
	for _, g := range gs {
		keys := l.keysOf(g)
		if len(keys) == 0 {
			l.t.Fatalf("no item of generation %d", g)
		}
		for _, k := range keys {
			out[k] = l.items.value(k)
			l.items.remove(k)
		}
	}
	return out
}

func (l *lab) restore(items map[string][]byte) {
	for k, v := range items {
		l.items.put(k, v)
	}
}

// made is the number of items of data keys, to see that nothing was made.
func (l *lab) made() int { return len(l.items.keysWith(l.prefix())) }

// seals seals a value and fails unless it is under generation want.
func (n *labNode) seals(want uint32) []byte {
	n.l.t.Helper()
	envl, g, err := n.e.sealAt(conformance.PurposeSeal, ruleScope)
	if err != nil || g != want {
		n.l.t.Fatalf("seal: generation %d, %v; want %d", g, err, want)
	}
	return envl
}

func (n *labNode) opens(envl []byte) {
	n.l.t.Helper()
	if err := n.e.openAt(conformance.PurposeSeal, ruleScope, envl); err != nil {
		n.l.t.Fatalf("open: %v", err)
	}
}

type outcome int

const (
	needsRotation outcome = iota + 1 // the newest generation is below the base
	waits                            // the generation to use does not open for this node
	noNumber                         // there is no number for the rotation, or nothing to rotate
	holds                            // the node is above the generation asked for
)

// want fails unless err is the refusal of an outcome.
func (n *labNode) want(err error, o outcome) {
	n.l.t.Helper()
	code, reason := connect.CodeUnavailable, seal.ReasonRotate
	switch {
	case o == waits && n.l.mode.underRoot:
		code, reason = connect.CodeFailedPrecondition, seal.ReasonBlob
	case o == waits:
		reason = seal.ReasonWrap
	case o == noNumber:
		code, reason = connect.CodeFailedPrecondition, seal.ReasonGeneration
	case o == holds:
		code, reason = connect.CodeFailedPrecondition, seal.ReasonHeld
	}
	if connect.CodeOf(err) != code || reasonOf(err) != reason {
		n.l.t.Fatalf("got %v, want %s %q", err, code, reason)
	}
}

func (n *labNode) sealRefused(o outcome) {
	n.l.t.Helper()
	_, g, err := n.e.sealAt(conformance.PurposeSeal, ruleScope)
	if err == nil {
		n.l.t.Fatalf("sealed under %d", g)
	}
	n.want(err, o)
}

func (n *labNode) rotate(target uint32) (*sealv1alpha1.RotateResponse, error) {
	res, err := n.e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: ruleScope, Generation: target}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// rotates fails unless a rotation answers with these numbers; it is finished when above is 0.
func (n *labNode) rotates(generation, above, far uint32) {
	n.l.t.Helper()
	r, err := n.rotate(0)
	if err != nil || r.GetGeneration() != generation || r.GetAbove() != above || r.GetFarAbove() != far || r.GetFinished() != (above == 0) {
		n.l.t.Fatalf("rotate: %v, %v; want generation %d, above %d, far above %d", r, err, generation, above, far)
	}
}

func (n *labNode) rotateRefused(o outcome) {
	n.l.t.Helper()
	before := n.l.made()
	r, err := n.rotate(0)
	if err == nil {
		n.l.t.Fatalf("rotated: %v", r)
	}
	n.want(err, o)
	if after := n.l.made(); after != before {
		n.l.t.Fatalf("a refused rotation made %d items", after-before)
	}
}

// told returns the generations of the warnings of a reason.
func (n *labNode) told(reason string) []uint32 {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []uint32
	for _, ev := range n.events {
		if ev.Action == seal.EventWarning && ev.Reason == reason {
			out = append(out, ev.Generation)
		}
	}
	return out
}

func (n *labNode) wantTold(reason string, want ...uint32) {
	n.l.t.Helper()
	if got := n.told(reason); !slices.Equal(got, want) {
		n.l.t.Fatalf("warnings %q of generations %v, want %v", reason, got, want)
	}
}

// ahead is a value sealed under generation g by a process that saw nothing else, made before the rest of the case.
func (l *lab) ahead(g uint32) []byte {
	l.t.Helper()
	l.good(g)
	return l.node(0).seals(g)
}

// held is two processes, A and B, that took 1 and 1025 and top, after which 1025 is deleted.
func (l *lab) heldAt(top uint32) (a, b *labNode) {
	l.t.Helper()
	l.good(1)
	a = l.node(0)
	a.seals(1)
	l.good(1025, top)
	b = l.node(0)
	b.seals(top)
	l.del(1025)
	a.e.block.Forget()
	b.e.block.Forget()
	return a, b
}

const noWraps = "under the root a generation has one item for every node: there is no wrap that a node can be without"

var ruleCases = []struct {
	n        int
	name     string
	notUnder string // why the case does not apply under the root
	run      func(t *testing.T, l *lab)
}{
	{n: 1, name: "one step is allowed", run: func(_ *testing.T, l *lab) {
		l.good(1, 1025)
		l.node(0).seals(1025)
	}},
	{n: 2, name: "one more than a step is not", run: func(_ *testing.T, l *lab) {
		v := l.ahead(1026)
		l.good(1)
		n := l.node(0)
		n.seals(1)
		n.opens(v)
		n.e.block.Forget()
		n.seals(1)
		n.wantTold(seal.WarningPassedOver, 1026)
	}},
	{n: 3, name: "a chain", run: func(_ *testing.T, l *lab) {
		l.good(1, 1025, 2049)
		l.node(0).seals(2049)
	}},
	{n: 4, name: "a chain with a hole", run: func(_ *testing.T, l *lab) {
		l.good(1, 1025, 2050)
		n := l.node(0)
		n.seals(1025)
		n.wantTold(seal.WarningPassedOver, 2050)
	}},
	{n: 5, name: "a number far above", run: func(_ *testing.T, l *lab) {
		l.good(1, 9000)
		n := l.node(0)
		n.seals(1)
		n.rotates(2, 0, 9000)
		n.seals(2)
	}},
	{n: 6, name: "opening does not raise the base", run: func(_ *testing.T, l *lab) {
		v := l.ahead(9000)
		l.good(1)
		n := l.node(0)
		n.opens(v)
		n.seals(1)
		n.opens(v)
		n.e.block.Forget()
		n.seals(1)
	}},
	{n: 7, name: "the least generation is the base", run: func(_ *testing.T, l *lab) {
		l.good(1, 2000)
		l.node(1000).seals(2000)
	}},
	{n: 8, name: "a far one that opens beside a near one that does not", notUnder: noWraps, run: func(_ *testing.T, l *lab) {
		back := l.withoutWrap(1)
		l.good(5000)
		n := l.node(0)
		n.sealRefused(waits)
		n.rotateRefused(waits)
		back()
		n.seals(1)
	}},
	{n: 9, name: "only far ones, a new process", run: func(_ *testing.T, l *lab) {
		l.good(5000, 5001)
		n := l.node(0)
		n.seals(5001)
		n.wantTold(seal.WarningPassedOver, 5000)
		n.rotates(5002, 0, 0)
	}},
	{n: 10, name: "only a far one, without a wrap", notUnder: noWraps, run: func(_ *testing.T, l *lab) {
		l.withoutWrap(5000)
		n := l.node(0)
		n.sealRefused(waits)
		n.rotateRefused(waits)
	}},
	{n: 11, name: "only a far one is left, the process had a near one", run: func(_ *testing.T, l *lab) {
		n := l.node(0)
		n.seals(1)
		l.del(1)
		l.good(5000)
		n.e.block.Forget()
		n.sealRefused(needsRotation)
		n.rotates(2, 0, 5000)
		n.seals(2)
	}},
	{n: 12, name: "only a far one is left, the options name a near one", run: func(_ *testing.T, l *lab) {
		l.good(5000)
		n := l.node(2)
		n.sealRefused(needsRotation)
		n.rotates(3, 0, 5000)
		n.seals(3)
	}},
	{n: 13, name: "a deleted generation is there again", run: func(t *testing.T, l *lab) {
		l.good(1, 2)
		n := l.node(0)
		n.seals(2)
		back := l.del(2)
		n.e.block.Forget()
		n.sealRefused(needsRotation)
		n.sealRefused(needsRotation)
		n.wantTold(seal.WarningRotate, 2)
		l.restore(back)
		made := l.made()
		n.seals(2)
		if l.made() != made {
			t.Fatal("something was made")
		}
	}},
	{n: 14, name: "no generation at all", run: func(_ *testing.T, l *lab) {
		n := l.node(0)
		n.rotateRefused(noNumber)
		n.seals(1)
	}},
	{n: 15, name: "all are gone, the same process", run: func(_ *testing.T, l *lab) {
		l.good(1, 2, 3)
		n := l.node(0)
		n.seals(3)
		l.del(1, 2, 3)
		n.e.block.Forget()
		n.seals(4)
	}},
	{n: 16, name: "all are gone, a new process, a least generation", run: func(t *testing.T, l *lab) {
		n := l.node(7)
		n.sealRefused(needsRotation)
		if l.made() != 0 {
			t.Fatal("a seal made a key")
		}
		n.rotates(8, 0, 0)
		n.seals(8)
	}},
	{n: 17, name: "a rotation passes junk over", run: func(_ *testing.T, l *lab) {
		l.good(1)
		l.junk(span(2, 9)...)
		n := l.node(0)
		n.rotates(10, 0, 0)
		n.seals(10)
	}},
	{n: 18, name: "junk at every number", run: func(_ *testing.T, l *lab) {
		l.good(1)
		l.junk(span(2, 1025)...)
		n := l.node(0)
		n.sealsAfter(1, 70) // one call asks the key port about so many items that do not open, and the next goes on
		n.rotateRefused(noNumber)
		n.seals(1)
		higher := l.node(2000)
		higher.rotates(2001, 0, 0)
		higher.seals(2001)
	}},
	{n: 19, name: "junk wraps for this node", run: func(_ *testing.T, l *lab) {
		l.good(1)
		used := l.node(0)
		used.seals(1)
		l.junk(span(2, 21)...)
		n := l.node(0)
		n.rotateRefused(waits)
		n.rotates(22, 0, 0)
		// A process that has used 1 makes its rotation at once: here the number is the next free one.
		l.del(22)
		used.e.block.Forget()
		used.rotates(22, 0, 0)
	}},
	{n: 20, name: "not finished, one step", notUnder: "under the root there is no generation for another node alone; case 21 holds the same with junk", run: func(_ *testing.T, l *lab) {
		l.good(1)
		l.withoutWrap(1001)
		n := l.node(0)
		n.rotates(2, 1001, 0)
		n.wantTold(seal.WarningUnfinished, 1001)
		next := l.node(1001)
		next.rotates(1002, 0, 0)
		next.seals(1002)
	}},
	{n: 21, name: "one step, the edge", run: func(_ *testing.T, l *lab) {
		l.good(1)
		l.junk(1026)
		n := l.node(0)
		n.rotates(2, 1026, 0)
		n.wantTold(seal.WarningUnfinished, 1026)
	}},
	{n: 22, name: "far above, the edge", run: func(_ *testing.T, l *lab) {
		l.good(1)
		l.junk(1027, 9000)
		n := l.node(0)
		n.rotates(2, 0, 1027)
		n.wantTold(seal.WarningUnfinished)
	}},
	{n: 23, name: "a held node", run: func(t *testing.T, l *lab) {
		_, b := l.heldAt(2049)
		a := l.node(0)
		a.rotates(2, 0, 2049)
		b.seals(2049)
		_, err := b.rotate(2)
		b.want(err, holds)
		restarted := l.node(0)
		made := l.made()
		r, err := restarted.rotate(2)
		if err != nil || r.GetGeneration() != 2 || l.made() != made {
			t.Fatalf("rotate to 2: %v, %v", r, err)
		}
		restarted.seals(2)
	}},
	{n: 24, name: "a generation comes back", run: func(_ *testing.T, l *lab) {
		l.good(1, 1001)
		back := l.del(1001)
		a := l.node(0)
		a.rotates(2, 0, 0)
		l.restore(back)
		a.e.block.Forget()
		a.seals(1001)
		l.node(0).seals(1001)
		a.rotates(1002, 0, 0)
	}},
	{n: 25, name: "the least generation is raised by more than a step", run: func(_ *testing.T, l *lab) {
		l.good(1)
		newer := l.node(5000)
		newer.sealRefused(needsRotation)
		newer.rotates(5001, 0, 0)
		v := newer.seals(5001)
		older := l.node(0)
		older.seals(1)
		older.opens(v)
		older.wantTold(seal.WarningPassedOver, 5001)
		updated := l.node(5000)
		updated.seals(5001)
		updated.wantTold(seal.WarningPassedOver)
	}},
	{n: 26, name: "two nodes 1025 apart", run: func(_ *testing.T, l *lab) {
		a, b := l.heldAt(1026)
		a.seals(1)
		b.seals(1026)
		l.node(0).seals(1) // a restart brings B back to 1
		a.rotates(2, 1026, 0)
		a.e.block.Forget()
		a.seals(1026)
		b.seals(1026)
	}},
	{n: 27, name: "two nodes far apart", run: func(_ *testing.T, l *lab) {
		a, b := l.heldAt(2049)
		a.rotates(2, 0, 2049)
		a.e.block.Forget()
		b.e.block.Forget()
		a.seals(2)
		b.seals(2049)
		l.node(0).seals(2) // a restart of B, down to the generation of A
		l.node(2049).seals(2049)
	}},
	{n: 28, name: "the highest least generation", run: func(t *testing.T, l *lab) {
		l.node(seal.MaxMinGeneration).sealRefused(needsRotation)
		if err := l.newBlock(seal.Purpose{ScopeMinGeneration: map[string]uint32{ruleScope: seal.MaxMinGeneration}}); err != nil {
			t.Fatal(err)
		}
		for name, p := range map[string]seal.Purpose{
			"MinGeneration":      {MinGeneration: seal.MaxMinGeneration + 1},
			"ScopeMinGeneration": {ScopeMinGeneration: map[string]uint32{ruleScope: seal.MaxMinGeneration + 1}},
		} {
			if err := l.newBlock(p); err == nil || !strings.Contains(err.Error(), "MinGeneration") {
				t.Fatalf("%s above the highest: %v", name, err)
			}
		}
		if seal.MaxMinGeneration != 4294901759 {
			t.Fatal(seal.MaxMinGeneration)
		}
	}},
	{n: 29, name: "a value under a far generation beside generation 1", run: func(_ *testing.T, l *lab) {
		// A value under 5000 still opens beside generation 1.
		v := l.ahead(5000)
		l.good(1)
		n := l.node(0)
		n.opens(v)
		n.seals(1)
	}},
}

func runRuleCases(t *testing.T, mode ruleMode) {
	for i, c := range ruleCases {
		if c.n != i+1 {
			t.Fatalf("case %d is number %d", i+1, c.n)
		}
		t.Run(fmt.Sprintf("case %02d %s", c.n, c.name), func(t *testing.T) {
			if mode.underRoot && c.notUnder != "" {
				t.Skip("does not apply: " + c.notUnder)
			}
			c.run(t, newLab(t, mode))
		})
	}
}

func TestRuleCasesFirstForm(t *testing.T) { runRuleCases(t, ruleModes[0]) }
func TestRuleCasesProven(t *testing.T)    { runRuleCases(t, ruleModes[1]) }
func TestRuleCasesUnderRoot(t *testing.T) { runRuleCases(t, ruleModes[2]) }

// Two instances rotate a line at the same time: with a target both answer with it and one key is made; without one, each makes at most
// one, and all instances then use the same.
func TestRuleTwoInstancesRotateAtOnce(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, target := range []uint32{2, 0} {
				l := newLab(t, mode)
				a, b := l.node(0), l.node(0)
				a.seals(1)
				b.seals(1)
				var wg sync.WaitGroup
				got := make([]uint32, 2)
				errs := make([]error, 2)
				for i, n := range []*labNode{a, b} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						r, err := n.rotate(target)
						got[i], errs[i] = r.GetGeneration(), err
					}()
				}
				wg.Wait()
				for i := range got {
					if errs[i] != nil || got[i] < 2 || got[i] > 3 || (target != 0 && got[i] != target) {
						t.Fatalf("target %d: %v, %v", target, got, errs)
					}
				}
				newest := max(got[0], got[1])
				a.e.block.Forget()
				b.e.block.Forget()
				a.seals(newest)
				b.seals(newest)
				if len(l.keysOf(newest+1)) != 0 {
					t.Fatal("a key too many")
				}
			}
		})
	}
}

// Seals go on while the line is rotated: each is under a generation of the line, and the next one after the last rotation is under it.
func TestRuleRotateDuringSeals(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			// A seal limit that the seals of this test do not reach: every rotation here is one of the test's.
			n := l.start(setup{limit: 1 << 30, reserve: 1 << 10})
			n.seals(1)
			done := make(chan struct{})
			var wg sync.WaitGroup
			// The seals end before the test does, also when a rotation fails it.
			stop := sync.OnceFunc(func() {
				close(done)
				wg.Wait()
			})
			defer stop()
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-done:
							return
						default:
						}
						if _, g, err := n.e.sealAt(conformance.PurposeSeal, ruleScope); err != nil || g < 1 || g > 4 {
							t.Errorf("seal: %d, %v", g, err)
							return
						}
					}
				}()
			}
			for _, g := range []uint32{2, 3, 4} {
				n.rotates(g, 0, 0)
			}
			stop()
			n.seals(4)
		})
	}
}

// The same target sent twice makes one key; a number that is not the next one is refused, and so is one below the current one.
func TestRuleATargetSentTwice(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			_, err := n.rotate(5)
			n.want(err, noNumber)
			for range 2 {
				r, err := n.rotate(2)
				if err != nil || r.GetGeneration() != 2 || !r.GetFinished() {
					t.Fatalf("%v, %v", r, err)
				}
			}
			if len(l.keysOf(3)) != 0 {
				t.Fatal("asking twice made two")
			}
			_, err = n.rotate(1)
			n.want(err, holds)
		})
	}
}

// An item that appears after the line was listed and before the new generation is written is in the answer of the rotation: what stands
// above the generation is read after the write.
func TestRuleAnItemThatAppearsBeforeTheWriteIsAbove(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			of := l.junkOf()
			var once sync.Once
			hook := func(req *storev1alpha1.TransactRequest) {
				for _, p := range req.GetPuts() {
					if strings.HasPrefix(string(p.GetKey()), l.prefix()) {
						once.Do(func() { l.items.put(of(500)) })
					}
				}
			}
			l.items.beforeTransact.Store(&hook)
			n.rotates(2, 500, 0)
			n.wantTold(seal.WarningUnfinished, 500)
		})
	}
}

// Another program erases a scope, and the scope is used again: once the line is empty, this instance makes the next generation above what
// it has taken, without a restart.
func TestRuleAnEmptyLineAfterAnEraseStartsAboveTheBase(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			var mu sync.Mutex
			now := time.Now()
			clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
			l := newLab(t, mode)
			running := l.start(setup{now: clock})
			running.seals(1)
			running.rotates(2, 0, 0)
			eraser := l.node(0)
			if _, err := eraser.e.client.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: ruleScope, Purposes: []string{conformance.PurposeSeal}})); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			now = now.Add(seal.DefaultCacheTTL + time.Second)
			mu.Unlock()
			running.seals(3)
			running.wantTold(seal.WarningLower, 0) // told once: another instance erased the line
		})
	}
}

// The instance that refuses for a missing generation makes a number above it, so that the missing number is not used again.
func TestRuleRotateOnTheInstanceThatRefuses(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			n.rotates(2, 0, 0)
			v := n.seals(2)
			l.del(2)
			n.e.block.Forget()
			n.sealRefused(needsRotation)
			// A value under an older generation still opens, and nothing was made.
			if len(l.keysOf(3)) != 0 {
				t.Fatal("the block rotated by itself")
			}
			n.rotates(3, 0, 0)
			n.seals(3)
			if err := n.e.openAt(conformance.PurposeSeal, ruleScope, v); err == nil {
				t.Fatal("a value of the missing generation opened")
			}
		})
	}
}

// A least generation for one scope holds for that scope alone, and the higher of it and the purpose's counts.
func TestRuleScopeMinGeneration(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			purposes := conformance.Purposes()
			for i := range purposes {
				if purposes[i].Name == conformance.PurposeSeal {
					purposes[i].MinGeneration = 2
					purposes[i].ScopeMinGeneration = map[string]uint32{ruleScope: 7, "low": 1}
				}
			}
			l := newLab(t, mode)
			n := l.start(setup{purposes: purposes})
			for scope, want := range map[string]uint32{ruleScope: 8, "low": 3, "other": 3} {
				_, _, err := n.e.sealAt(conformance.PurposeSeal, scope)
				n.want(err, needsRotation)
				r, err := n.e.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: scope}))
				if err != nil || r.Msg.GetGeneration() != want {
					t.Fatalf("%s: %v, %v; want %d", scope, r, err, want)
				}
			}
		})
	}
}

// A mark answers for its rotation as Rotate does, and the block's own rotation at the seal limit reports one that is not finished.
func TestRuleTheBlocksOwnRotationsSayWhenNotFinished(t *testing.T) {
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			l := newLab(t, mode)
			n := l.node(0)
			n.seals(1)
			l.junk(500)
			res, err := n.e.client.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: ruleScope, Generation: 1}))
			if err != nil || res.Msg.GetFinished() || res.Msg.GetAbove() != 500 || res.Msg.GetFarAbove() != 0 {
				t.Fatalf("mark: %v, %v", res, err)
			}
			n.wantTold(seal.WarningUnfinished, 500)

			l = newLab(t, mode)
			n = l.start(setup{limit: 2, reserve: 1})
			n.seals(1)
			l.junk(500)
			n.seals(1)
			n.seals(2)
			n.wantTold(seal.WarningUnfinished, 500)
		})
	}
}

// modelLine is a line of the model: which numbers have an item, and of what kind.
type modelLine struct{ good, junk, noWrap []uint32 }

// model is rules 1 to 6 written a second time, for a process that has not had the line: what a seal does, and what a rotation does.
type model struct {
	sealsUnder uint32  // 0 when a seal is refused
	refusal    outcome // of the seal
}

func taken(set []uint32, base uint32) (got uint32) {
	top := base
	for _, g := range set {
		if g > top && g-top > 1024 {
			return got
		}
		got, top = g, max(top, g)
	}
	return got
}

// newestOf applies rules 2 to 4: newest is 0 for none.
func newestOf(least uint32, all, can []uint32) (newest uint32, waiting bool) {
	base := max(1, least)
	if g := taken(can, base); g != 0 {
		return g, false
	}
	if g := taken(all, base); g != 0 {
		return g, true
	}
	switch {
	case least > 0 || len(all) == 0:
		return 0, false
	case len(can) > 0:
		return taken(can, can[0]), false
	}
	return taken(all, all[0]), true
}

func modelOf(line modelLine, least uint32) (sealing, rotating model, rotated [3]uint32) {
	all := slices.Sorted(slices.Values(slices.Concat(line.good, line.junk, line.noWrap)))
	can := slices.Sorted(slices.Values(slices.Concat(line.good, line.junk)))
	base := max(1, least)
	newest, waiting, aside := uint32(0), false, false
	for {
		newest, waiting = newestOf(least, all, can)
		if waiting || !slices.Contains(line.junk, newest) {
			break
		}
		aside = true
		can = slices.DeleteFunc(can, func(g uint32) bool { return g == newest })
	}
	below := newest < base && least > 0
	switch {
	case len(all) == 0:
		if least > 1 {
			sealing.refusal = needsRotation
		} else {
			sealing.sealsUnder = 1
		}
	case waiting:
		sealing.refusal = waits
	case below:
		sealing.refusal = needsRotation
	default:
		sealing.sealsUnder = newest
	}
	// Rule 6.
	switch {
	case len(all) == 0 && least == 0:
		rotating.refusal = noNumber
		return sealing, rotating, rotated
	case waiting && (least == 0 || !aside):
		rotating.refusal = waits
		return sealing, rotating, rotated
	}
	top := base
	if !waiting && !below && len(all) > 0 {
		top = max(base, newest)
	}
	made := top + 1
	for slices.Contains(all, made) {
		made++
	}
	if made > top+1024 {
		rotating.refusal = noNumber
		return sealing, rotating, rotated
	}
	rotated[0] = made
	for _, g := range all {
		switch {
		case g > made && g-made <= 1024:
			rotated[1] = max(rotated[1], g)
		case g > made && rotated[2] == 0:
			rotated[2] = g
		}
	}
	return sealing, rotating, rotated
}

// Random lines, from fixed seeds, against the model: a seal of a new process, and a rotation of another one.
func TestRuleRandomLinesAgainstAModel(t *testing.T) {
	// Numbers about the edges of a step.
	numbers := []uint32{1, 2, 3, 4, 5, 1000, 1023, 1024, 1025, 1026, 1027, 2000, 2048, 2049, 2050, 2051, 3073, 4000, 9000}
	leasts := []uint32{0, 0, 0, 1, 2, 1000, 1026, 2049, 5000}
	for _, mode := range ruleModes {
		t.Run(mode.name, func(t *testing.T) {
			for seed := range uint64(24) {
				r := rand.New(rand.NewPCG(seed, 1024)) //nolint:gosec // the seeds are fixed
				var line modelLine
				for _, g := range numbers {
					if r.IntN(4) != 0 {
						continue
					}
					switch kind := r.IntN(4); {
					case kind == 0:
						line.junk = append(line.junk, g)
					case kind == 1 && !mode.underRoot:
						line.noWrap = append(line.noWrap, g)
					default:
						line.good = append(line.good, g)
					}
				}
				if len(line.junk) > 10 {
					continue // more than a rotation puts aside: cases 18 and 19
				}
				least := leasts[r.IntN(len(leasts))]
				sealing, rotating, rotated := modelOf(line, least)

				l := newLab(t, mode)
				l.good(line.good...)
				for _, g := range line.noWrap {
					l.withoutWrap(g)
				}
				l.junk(line.junk...)
				say := fmt.Sprintf("seed %d: %+v, least %d", seed, line, least)

				n := l.node(least)
				// The rotation first, on its own process: a seal that makes the first key would change the line.
				rn := l.node(least)
				_, g, err := n.e.sealAt(conformance.PurposeSeal, ruleScope)
				if sealing.sealsUnder != 0 {
					if err != nil || g != sealing.sealsUnder {
						t.Fatalf("%s: sealed under %d, %v; want %d", say, g, err, sealing.sealsUnder)
					}
				} else {
					if err == nil {
						t.Fatalf("%s: sealed under %d, want a refusal", say, g)
					}
					n.want(err, sealing.refusal)
				}
				if len(line.good)+len(line.junk)+len(line.noWrap) == 0 {
					for _, k := range l.items.keysWith(l.prefix()) {
						l.items.remove(k)
					}
				}
				res, err := rn.rotate(0)
				if rotating.refusal != 0 {
					if err == nil {
						t.Fatalf("%s: rotated to %d, want a refusal", say, res.GetGeneration())
					}
					rn.want(err, rotating.refusal)
					continue
				}
				if got := [3]uint32{res.GetGeneration(), res.GetAbove(), res.GetFarAbove()}; err != nil || got != rotated || res.GetFinished() != (rotated[1] == 0) {
					t.Fatalf("%s: rotate: %v, %v; want %v", say, got, err, rotated)
				}
			}
		})
	}
}
