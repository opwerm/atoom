package seal_test

// These tests say what a block does when items of the store are not there or do not open.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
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
	"atoom.id/store/memory"
)

// held is a store call that waits: at is closed when it arrives, and it goes on when release is closed.
type held struct{ at, release chan struct{} }

// counted counts the calls of one instance to the store, can fail or hold one of them, and can run a step after one.
type counted struct {
	storev1alpha1connect.ItemServiceClient
	gets, queries, puts, deletes atomic.Int64
	failNext                     atomic.Bool            // the next read of an item fails
	holdNext                     atomic.Pointer[held]   // the next transaction waits
	afterQuery                   atomic.Pointer[func()] // runs once, after the next listing is answered
	afterEmpty                   atomic.Pointer[func()] // runs once, after the next listing of proven wraps that finds none
	failMarks                    atomic.Bool            // reads of marks fail
	failWrite                    atomic.Bool            // the next transaction fails
}

func (c *counted) Get(ctx context.Context, req *connect.Request[storev1alpha1.ItemGetRequest]) (*connect.Response[storev1alpha1.ItemGetResponse], error) {
	c.gets.Add(1)
	if c.failNext.CompareAndSwap(true, false) || (c.failMarks.Load() && bytes.Contains(req.Msg.GetKey(), []byte("/mark2/"))) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("down"))
	}
	return c.ItemServiceClient.Get(ctx, req)
}

func (c *counted) Query(ctx context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	c.queries.Add(1)
	res, err := c.ItemServiceClient.Query(ctx, req)
	if f := c.afterQuery.Swap(nil); f != nil {
		(*f)()
	}
	if err == nil && len(res.Msg.GetItems()) == 0 && bytes.Contains(req.Msg.GetPrefix(), []byte("/wrap2/")) {
		if f := c.afterEmpty.Swap(nil); f != nil {
			(*f)()
		}
	}
	return res, err
}

func (c *counted) Transact(ctx context.Context, req *connect.Request[storev1alpha1.TransactRequest]) (*connect.Response[storev1alpha1.TransactResponse], error) {
	if h := c.holdNext.Swap(nil); h != nil {
		close(h.at)
		<-h.release
	}
	if c.failWrite.CompareAndSwap(true, false) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("down"))
	}
	res, err := c.ItemServiceClient.Transact(ctx, req)
	if err == nil {
		c.puts.Add(int64(len(req.Msg.GetPuts())))
		c.deletes.Add(int64(len(req.Msg.GetDeletes())))
	}
	return res, err
}

type world struct {
	t     *testing.T
	items storev1alpha1connect.ItemServiceClient
	mu    sync.Mutex
	now   time.Time
	list  []*ecdh.PublicKey
	multi bool          // the blocks are given the list of recipients
	form  seal.WrapForm // WrapsProven unless a test sets it
	limit uint64        // of seals for a generation, when a test sets it: reserved one at a time
	// macFloor is the MinGeneration of the mac purpose of the nodes started from here on.
	macFloor uint32
}

type node struct {
	w         *world
	b         *seal.Block
	keys      *fakeKeys
	store     *counted
	untrusted atomic.Int64
	mu        sync.Mutex
	warnings  []seal.Event
	noCreate  atomic.Bool // the rules let no call make a missing key
}

// warned is how often the node warned of a line for a reason.
func (n *node) warned(reason string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, e := range n.warnings {
		if e.Reason == reason {
			c++
		}
	}
	return c
}

func newWorld(t *testing.T, multi bool) *world {
	t.Helper()
	s, err := memory.New(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(s.Handler())
	t.Cleanup(stop)
	return &world{t: t, items: storev1alpha1connect.NewItemServiceClient(hc, "http://store", call.ClientOptions()...), now: time.Now(), multi: multi, form: seal.WrapsProven}
}

func (w *world) clock() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now }

func (w *world) advance(d time.Duration) { w.mu.Lock(); defer w.mu.Unlock(); w.now = w.now.Add(d) }

// expire ends everything that any cache holds.
func (w *world) expire() { w.advance(seal.DefaultCacheTTL + time.Second) }

// node starts an instance. With keys it is a restart of the instance that holds them.
func (w *world) node(keys *fakeKeys, minGeneration uint32) *node {
	w.t.Helper()
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == conformance.PurposeSeal {
			purposes[i].MinGeneration = minGeneration
		}
		if purposes[i].Name == conformance.PurposeMac {
			purposes[i].MinGeneration = w.macFloor
		}
	}
	if keys == nil {
		keys = newFakeKeys(seal.KeyPurposes("", purposes))
	}
	khc, stop := socket.InProcess(keyv1alpha1connect.NewKeyStoreServiceHandler(keys))
	w.t.Cleanup(stop)
	n := &node{w: w, keys: keys, store: &counted{ItemServiceClient: w.items}}
	var recipients seal.Recipients
	if w.multi {
		recipients = func(context.Context) ([]*ecdh.PublicKey, error) { return w.list, nil }
	}
	var reserve uint32
	if w.limit > 0 {
		reserve = 1
	}
	b, err := seal.New(context.Background(), seal.Options{
		SealsPerGeneration: w.limit, SealReservation: reserve,
		Keys:  keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items: n.store, Purposes: purposes, Installation: "test", Wraps: w.form,
		Rules: seal.RulesFunc(func(context.Context, seal.Request) (seal.Decision, error) {
			return seal.Decision{MayCreate: !n.noCreate.Load()}, nil
		}),
		Recipients: recipients, Now: w.clock,
		Observe: func(_ context.Context, e seal.Event) {
			switch e.Action {
			case seal.EventUntrusted:
				n.untrusted.Add(1)
			case seal.EventWarning:
				n.mu.Lock()
				defer n.mu.Unlock()
				n.warnings = append(n.warnings, e)
			}
		},
	})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(b.Close)
	n.b = b
	return n
}

func (n *node) sealIn(scope string) ([]byte, error) {
	res, err := n.b.Seal(context.Background(), connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: scope, Address: []string{"a"}, Plaintext: []byte("v")}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetEnvelope(), nil
}

func (n *node) trySeal() ([]byte, error) { return n.sealIn("t1") }

// seals seals a value and fails the test unless it is under generation want.
func (n *node) seals(want uint32) []byte {
	n.w.t.Helper()
	envl, err := n.trySeal()
	if err != nil {
		n.w.t.Fatalf("seal: %v", err)
	}
	if g := generation(n.w.t, envl); g != want {
		n.w.t.Fatalf("sealed under generation %d, want %d", g, want)
	}
	return envl
}

// refuses fails the test unless a seal is unavailable with reason wrap.
func (n *node) refuses() {
	n.w.t.Helper()
	if _, err := n.trySeal(); connect.CodeOf(err) != connect.CodeUnavailable || reasonOf(err) != seal.ReasonWrap {
		n.w.t.Fatalf("a seal that is to be refused: %v", err)
	}
}

func (n *node) open(envl []byte) error {
	_, err := n.b.Open(context.Background(), connect.NewRequest(&sealv1alpha1.OpenRequest{Items: []*sealv1alpha1.OpenItem{
		{Purpose: conformance.PurposeSeal, Scope: "t1", Address: []string{"a"}, Envelope: envl},
	}}))
	return err
}

func (n *node) rotate() (uint32, error) {
	res, err := n.b.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: "t1"}))
	if err != nil {
		return 0, err
	}
	return res.Msg.GetGeneration(), nil
}

// rotates fails the test unless a rotation gives generation want.
func (n *node) rotates(want uint32) {
	n.w.t.Helper()
	if g, err := n.rotate(); err != nil || g != want {
		n.w.t.Fatalf("rotate: %d, %v, want %d", g, err, want)
	}
}

func (n *node) mark(g uint32) {
	n.w.t.Helper()
	if _, err := n.b.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t1", Generation: g})); err != nil {
		n.w.t.Fatalf("mark: %v", err)
	}
}

func (n *node) erase() {
	n.w.t.Helper()
	if _, err := n.b.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t1", Purposes: []string{conformance.PurposeSeal}})); err != nil {
		n.w.t.Fatalf("erase: %v", err)
	}
}

func (n *node) mac(purpose string, generation uint32, existing bool) ([]byte, error) {
	res, err := n.b.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: purpose, Scope: "t1", Label: "l", Input: []byte("in"), Generation: generation, Existing: existing}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetMac(), nil
}

func (n *node) rewrap(remove bool) {
	n.w.t.Helper()
	if _, err := n.b.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{RemoveUnlisted: remove})); err != nil {
		n.w.t.Fatalf("rewrap: %v", err)
	}
}

func wrapName(g uint32, recipient string) string {
	return "seal/wrap2/t1/" + conformance.PurposeSeal + "/" + strconv.FormatUint(uint64(g), 10) + "/" + recipient
}

func (w *world) get(key string) []byte {
	res, err := w.items.Get(context.Background(), connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte(key), Linearizable: true}))
	if err != nil {
		return nil
	}
	return res.Msg.GetItem().GetValue()
}

func (w *world) write(puts []*storev1alpha1.Put, deletes []*storev1alpha1.Delete) {
	w.t.Helper()
	if _, err := w.items.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{Puts: puts, Deletes: deletes})); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) put(key string, v []byte) {
	w.t.Helper()
	w.write([]*storev1alpha1.Put{{Key: []byte(key), Value: v}}, nil)
}

func (w *world) del(keys ...string) {
	w.t.Helper()
	for _, k := range keys {
		if w.get(k) == nil {
			w.t.Fatalf("no item %s", k)
		}
		w.write(nil, []*storev1alpha1.Delete{{Key: []byte(k)}})
	}
}

// line12 is one instance with generations 1 and 2 of a line, and a value under each.
func line12(t *testing.T) (w *world, a *node, one, two []byte) {
	t.Helper()
	w = newWorld(t, false)
	a = w.node(nil, 0)
	one = a.seals(1)
	a.rotates(2)
	two = a.seals(2)
	return w, a, one, two
}

// With the wraps of 2 gone, a running instance (once its cache ended, or after Forget) and a new one seal under 1. The running one warns,
// once; the new one has nothing to compare with.
func TestOwnWrapsRemovedGenerationIsLower(t *testing.T) {
	for name, end := range map[string]func(*world, *node){
		"ttl":    func(w *world, _ *node) { w.expire() },
		"forget": func(_ *world, a *node) { a.b.Forget() },
	} {
		t.Run(name, func(t *testing.T) {
			w, a, _, _ := line12(t)
			if a.warned(seal.WarningLower) != 0 {
				t.Fatal("warned before")
			}
			w.del(wrapName(2, a.b.Recipient()))
			end(w, a)
			a.seals(1)
			a.b.Forget()
			a.seals(1)
			if n := a.warned(seal.WarningLower); n != 1 {
				t.Fatalf("%d warnings", n)
			}
			b := w.node(a.keys, 0)
			b.seals(1)
			if b.warned(seal.WarningLower) != 0 || a.untrusted.Load() != 0 {
				t.Fatal("told")
			}
		})
	}
}

// An Erase of this instance starts the line again with no warning, a call that reads the line while it runs included. An Erase of another
// instance is a lower generation here, told once, and once more when the line is lower again.
func TestOwnWrapsLowerAfterAnErase(t *testing.T) {
	w, a, _, _ := line12(t)
	during := func() {
		w.expire()
		_, _ = a.trySeal()
	}
	a.store.afterEmpty.Store(&during)
	a.erase()
	if a.store.afterEmpty.Load() != nil {
		t.Fatal("no call ran during the Erase")
	}
	a.b.Forget()
	a.seals(3) // the call found no generation, with 1 and 2 held here, and made the next one
	if n := a.warned(seal.WarningLower); n != 0 {
		t.Fatalf("%d warnings of its own Erase", n)
	}
	a.erase()
	a.seals(1) // after an Erase of this instance, the lowest number

	w, a, _, _ = line12(t)
	w.node(a.keys, 0).erase()
	for range 4 {
		w.expire()
		a.seals(3) // the line has no generation, and this instance has held 1 and 2
	}
	if n := a.warned(seal.WarningLower); n != 1 {
		t.Fatalf("%d warnings", n)
	}
	a.rotates(4)
	a.rotates(5)
	w.del(wrapName(5, a.b.Recipient()))
	w.expire()
	a.seals(4)
	a.b.Forget()
	a.seals(4)
	if n := a.warned(seal.WarningLower); n != 2 {
		t.Fatalf("%d warnings", n)
	}
}

// A rotation between a listing and its check is no lower generation. In both forms of wrap.
func TestOwnWrapsLowerNotToldForARotationMeanwhile(t *testing.T) {
	for _, form := range []seal.WrapForm{seal.WrapsProven, seal.WrapsFirstForm} {
		w := newWorld(t, false)
		w.form = form
		a := w.node(nil, 0)
		a.seals(1)
		a.rotates(2)
		a.seals(2)
		w.expire()
		during := func() { a.rotates(3) }
		a.store.afterQuery.Store(&during)
		if _, err := a.trySeal(); err != nil {
			t.Fatal(err)
		}
		if a.store.afterQuery.Load() != nil || a.warned(seal.WarningLower) != 0 {
			t.Fatalf("form %d: %d warnings", form, a.warned(seal.WarningLower))
		}
	}
}

// A lower generation is told also when its use is refused.
func TestOwnWrapsLowerToldOnARefusedGeneration(t *testing.T) {
	w, a, b, _ := twoNodes(t)
	a.rotates(3)
	w.del(wrapName(3, a.b.Recipient()), wrapName(3, b.b.Recipient()))
	replaceWrap(t, w, a, b, "not an item")
	w.expire()
	a.refuses()
	if n := a.warned(seal.WarningLower); n != 1 {
		t.Fatalf("%d warnings", n)
	}
}

// With several recipients and only this instance's wrap of 2 gone, the line stays at 2: calls are refused with reason wrap, and one
// warning is told. In both forms of wrap.
func TestOwnWrapRemovedWithPeersRefuses(t *testing.T) {
	for _, form := range []seal.WrapForm{seal.WrapsProven, seal.WrapsFirstForm} {
		w := newWorld(t, true)
		w.form = form
		a, b := w.node(nil, 0), w.node(nil, 0)
		w.list = []*ecdh.PublicKey{a.b.WrappingKey(), b.b.WrappingKey()}
		a.seals(1)
		a.rotates(2)
		key := wrapName(2, a.b.Recipient())
		if form == seal.WrapsFirstForm {
			key = "seal/wrap/t1/" + conformance.PurposeSeal + "/2/" + a.b.Recipient()
		}
		w.del(key)
		w.expire()
		for _, n := range []*node{a, w.node(a.keys, 0), w.node(a.keys, 2)} {
			n.refuses()
			n.refuses()
			if c := n.warned(seal.WarningNotWrapped); c != 1 {
				t.Fatalf("form %d: %d warnings", form, c)
			}
		}
	}
}

// A pass that drops a key whose own wrap is gone forgets the current generation of its line too: the next call reads the store, and tells
// what it finds.
func TestOwnWrapsRemovedPassForgetsTheLine(t *testing.T) {
	w, a, one, _ := line12(t)
	w.del(wrapName(2, a.b.Recipient()))
	a.rewrap(false)
	a.seals(1)
	if n := a.warned(seal.WarningLower); n != 1 {
		t.Fatalf("%d warnings", n)
	}
	if err := a.open(one); err != nil {
		t.Fatal(err)
	}
}

// A rotation starts above the highest generation held.
func TestOwnWrapsRotationStartsAboveTheHeld(t *testing.T) {
	for _, form := range []seal.WrapForm{seal.WrapsProven, seal.WrapsFirstForm} {
		w := newWorld(t, false)
		w.form = form
		a := w.node(nil, 0)
		a.seals(1)
		a.rotates(2)
		a.seals(2)
		prefix := "seal/wrap2/t1/"
		if form == seal.WrapsFirstForm {
			prefix = "seal/wrap/t1/"
		}
		w.del(prefix + conformance.PurposeSeal + "/2/" + a.b.Recipient())
		a.b.Forget()
		a.rotates(3)
		a.seals(3)
	}
}

// The same for a floor that moves a line up.
func TestOwnWrapsFloorStartsAboveTheHeld(t *testing.T) {
	w, a, _, _ := line12(t)
	n := w.node(a.keys, 2)
	n.seals(2)
	w.del(wrapName(2, a.b.Recipient()))
	w.expire()
	n.seals(3)
}

// The current generation and the marks are read from the items of the store. This checks which generation a floor and a running instance
// use when the mark of 1 and the wrap of 2 are not among them.
func TestOwnWrapsFloorAndCurrentFromTheStore(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	a.seals(1)
	a.mark(1)
	a.seals(2)
	w.del(wrapName(2, a.b.Recipient()), "seal/mark2/t1/"+conformance.PurposeSeal+"/1")
	w.expire()
	w.node(a.keys, 2).seals(2)
	w.del(wrapName(2, a.b.Recipient()))
	a.seals(1)
}

// No key is made under a number that is marked compromised: a rotation and a floor pass over it.
func TestOwnWrapsMarkedNumberIsPassedOver(t *testing.T) {
	marked := func(t *testing.T) (*world, *node) {
		t.Helper()
		w, a, _, _ := line12(t)
		a.mark(2)
		w.del(wrapName(2, a.b.Recipient()), wrapName(3, a.b.Recipient()))
		return w, a
	}
	t.Run("rotate", func(t *testing.T) {
		w, a := marked(t)
		n := w.node(a.keys, 0)
		n.rotates(3)
		n.seals(3)
		if w.get(wrapName(2, a.b.Recipient())) != nil {
			t.Fatal("a wrap of the marked number")
		}
	})
	t.Run("floor", func(t *testing.T) {
		w, a := marked(t)
		w.node(a.keys, 2).seals(3)
	})
}

// A cached current generation whose key and wraps are not there is read again, and no key is made at it: a marked number included.
func TestOwnWrapsMarkedNumberIsNotMadeAgain(t *testing.T) {
	w, a, _, _ := line12(t)
	a.b.DropCachedKey("t1", conformance.PurposeSeal, 2)
	w.node(a.keys, 0).mark(2)
	w.del(wrapName(2, a.b.Recipient()), wrapName(3, a.b.Recipient()))
	a.seals(1)
	if w.get(wrapName(2, a.b.Recipient())) != nil {
		t.Fatal("a wrap of the marked number")
	}
}

// Where the caller names the generation there is no other number: a marked one with no key is refused.
func TestOwnWrapsMarkedNumberOfTheCaller(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	mark, err := proto.Marshal(&sealv1alpha1.GenerationMark{Compromised: true})
	if err != nil {
		t.Fatal(err)
	}
	w.put("seal/mark2/t1/"+conformance.PurposeEpoch+"/7", mark)
	if _, err := a.mac(conformance.PurposeEpoch, 7, false); connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != seal.ReasonCompromised {
		t.Fatalf("%v", err)
	}
	if w.get("seal/wrap2/t1/"+conformance.PurposeEpoch+"/7/"+a.b.Recipient()) != nil {
		t.Fatal("a wrap of the marked number")
	}
}

// With MinGeneration 2 and no wrap of 2 in the store, the floor makes the key of 2 with a new make.
func TestOwnWrapsMinGenerationMakesItsNumber(t *testing.T) {
	w, a, _, two := line12(t)
	w.del(wrapName(2, a.b.Recipient()))
	n := w.node(a.keys, 2)
	n.seals(2)
	if err := n.open(two); reasonOf(err) != seal.ReasonOpen {
		t.Fatalf("%v", err)
	}
}

// With one recipient, an item under its own label at the floor that is no wrap of it makes the line go to the next number.
func TestOwnWrapsOwnItemAtTheFloor(t *testing.T) {
	w, a, _, _ := line12(t)
	w.put(wrapName(2, a.b.Recipient()), []byte("not an item"))
	n := w.node(a.keys, 2)
	n.seals(3)
	if n.untrusted.Load() != 1 {
		t.Fatalf("%d facts", n.untrusted.Load())
	}
}

// An item under another label counts as a generation.
func TestOwnWrapsItemOfAnotherLabelRefuses(t *testing.T) {
	for name, g := range map[string]uint32{"at the floor": 2, "at the highest number": math.MaxUint32} {
		t.Run(name, func(t *testing.T) {
			w, a, _, _ := line12(t)
			w.del(wrapName(2, a.b.Recipient()))
			w.put(wrapName(g, "another"), []byte("not an item"))
			n := w.node(a.keys, 2)
			n.refuses()
			n.refuses()
			if n.untrusted.Load() != 0 || n.warned(seal.WarningNotWrapped) != 1 {
				t.Fatalf("%d facts, %d warnings", n.untrusted.Load(), n.warned(seal.WarningNotWrapped))
			}
			n.mu.Lock()
			e := n.warnings[0]
			n.mu.Unlock()
			if e.Generation != g || e.Scope != "t1" || e.Purpose != conformance.PurposeSeal || e.Recipient != "" {
				t.Fatalf("%+v", e)
			}
			if g == math.MaxUint32 {
				if _, err := n.rotate(); reasonOf(err) != seal.ReasonGeneration {
					t.Fatalf("rotate: %v", err)
				}
			}
		})
	}
}

// atTheHighest is an instance whose floor is the highest number, with the key of it cached for longer than the current generation, and
// then with no wrap of the line left. A floor meets a key that the instance holds at its own number only there: below it, a new
// generation starts above the held ones.
func atTheHighest(t *testing.T) (w *world, n *node) {
	t.Helper()
	w, a, _, _ := line12(t)
	n = w.node(a.keys, math.MaxUint32)
	envl := n.seals(math.MaxUint32)
	w.advance(seal.DefaultCacheTTL * 2 / 3)
	n.b.DropCachedKey("t1", conformance.PurposeSeal, math.MaxUint32)
	if err := n.open(envl); err != nil {
		t.Fatal(err)
	}
	w.del(wrapName(1, a.b.Recipient()), wrapName(2, a.b.Recipient()), wrapName(math.MaxUint32, a.b.Recipient()))
	w.advance(seal.DefaultCacheTTL * 2 / 5)
	return w, n
}

// A floor that meets a cached key with no wrap makes the key and its wraps.
func TestOwnWrapsCachedKeyWithoutWrapIsNotMade(t *testing.T) {
	w, n := atTheHighest(t)
	kept := n.seals(math.MaxUint32)
	if w.get(wrapName(math.MaxUint32, n.b.Recipient())) == nil {
		t.Fatal("no wrap was written")
	}
	w.expire()
	if err := n.open(kept); err != nil {
		t.Fatalf("what was sealed: %v", err)
	}
}

// A store that does not answer the read of the wrap of a cached key is an error, not a yes and not a no.
func TestOwnWrapsCachedKeyWithAFailingRead(t *testing.T) {
	_, n := atTheHighest(t)
	n.store.failNext.Store(true)
	if _, err := n.trySeal(); reasonOf(err) != seal.ReasonStore {
		t.Fatalf("%v", err)
	}
	n.seals(math.MaxUint32)
}

// A cached key counts as made only while the store has the wrap it came from. When it has not, a make of that number that is under way is
// told not to keep its key.
func TestOwnWrapsCachedKeyAndItsWrap(t *testing.T) {
	ask := func(a *node) (bool, bool) {
		t.Helper()
		held, stale, err := a.b.HeldKey(context.Background(), "t1", conformance.PurposeSeal, 2)
		if err != nil {
			t.Fatal(err)
		}
		return held, stale
	}
	w, a, b, _ := twoNodes(t)
	if held, stale := ask(a); !held || stale {
		t.Fatalf("with its wrap: held %t, stale %t", held, stale)
	}
	replaceWrap(t, w, a, b, "same ephemeral, maker B")
	if held, stale := ask(a); held || !stale {
		t.Fatalf("with another wrap: held %t, stale %t", held, stale)
	}
	if a.b.CachedKeys() != 1 { // the key of 1
		t.Fatalf("%d keys", a.b.CachedKeys())
	}
}

// A make that drops a cached key does not wait for the calls that use it: a seal that the store holds back stops no other line.
func TestOwnWrapsDroppedKeyInUseStopsNoOtherLine(t *testing.T) {
	const patience = time.Minute // for a slow machine: the test waits this long only when it fails
	w, a, _, _ := line12(t)
	envl := w.node(a.keys, math.MaxUint32).seals(math.MaxUint32) // the highest number: a floor meets a held key at its own number only there
	n := w.node(a.keys, math.MaxUint32)
	n.mark(1) // reads and caches the current generation, the highest
	w.advance(seal.DefaultCacheTTL * 2 / 3)
	n.b.DropCachedKey("t1", conformance.PurposeSeal, math.MaxUint32)
	if err := n.open(envl); err != nil { // the key now lives longer than the current generation
		t.Fatal(err)
	}
	h := &held{at: make(chan struct{}), release: make(chan struct{})}
	n.store.holdNext.Store(h)
	var calls sync.WaitGroup
	release := sync.OnceFunc(func() { close(h.release) })
	t.Cleanup(func() { release(); calls.Wait() })
	calls.Go(func() { _, _ = n.trySeal() }) // holds the cached key, and waits for the counter
	<-h.at
	w.del(wrapName(1, a.b.Recipient()), wrapName(2, a.b.Recipient()), wrapName(math.MaxUint32, a.b.Recipient()))
	w.advance(seal.DefaultCacheTTL * 2 / 5)
	calls.Go(func() { _, _ = n.trySeal() }) // finds no generation, and makes the floor's
	deadline := time.Now().Add(patience)
	for w.get(wrapName(math.MaxUint32, a.b.Recipient())) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the make did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	other := make(chan error, 1)
	calls.Go(func() {
		_, err := n.b.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeSeal, Scope: "t2"}))
		if err == nil {
			_, err = n.sealIn("t3")
		}
		other <- err
	})
	select {
	case err := <-other:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("another line waits")
	}
}

// The same when it is a read of the current generation that drops the key: a call for that line is answered while another use of the key
// is held back.
func TestOwnWrapsDroppedKeyInUseStopsNoReadOfTheLine(t *testing.T) {
	w, a, b, two := twoNodes(t)
	n := w.node(a.keys, 0)
	n.mark(1) // reads and caches the current generation, 2
	w.advance(seal.DefaultCacheTTL * 2 / 3)
	n.b.DropCachedKey("t1", conformance.PurposeSeal, 2)
	if err := n.open(two); err != nil {
		t.Fatal(err)
	}
	h := &held{at: make(chan struct{}), release: make(chan struct{})}
	n.store.holdNext.Store(h)
	var calls sync.WaitGroup
	release := sync.OnceFunc(func() { close(h.release) })
	t.Cleanup(func() { release(); calls.Wait() })
	calls.Go(func() { _, _ = n.trySeal() })
	<-h.at
	replaceWrap(t, w, a, b, "not an item")
	w.advance(seal.DefaultCacheTTL * 2 / 5)
	got := make(chan error, 1)
	calls.Go(func() {
		_, err := n.trySeal()
		got <- err
	})
	select {
	case err := <-got:
		if reasonOf(err) != seal.ReasonWrap {
			t.Fatalf("%v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the call waits")
	}
}

// A read of the current generation that drops a cached key, because the listed wrap is another one, tells a make of that number under way
// not to keep its key.
func TestOwnWrapsReadOfTheLineAndItsWrap(t *testing.T) {
	w, a, b, _ := twoNodes(t)
	read := func() bool {
		t.Helper()
		g, stale, err := a.b.ReadCurrent(context.Background(), "t1", conformance.PurposeSeal, 2)
		if err != nil || g != 2 {
			t.Fatalf("%d, %v", g, err)
		}
		return stale
	}
	if read() {
		t.Fatal("told with its wrap")
	}
	replaceWrap(t, w, a, b, "not an item")
	if !read() {
		t.Fatal("not told with another wrap")
	}
}

// No key is made at a number that a floor or a rotation reads: a seal and a Mac that find no wrap at the current generation read the line
// again.
func TestOwnWrapsNoKeyAtAReadNumber(t *testing.T) {
	w, a, _, _ := line12(t)
	other := wrapName(math.MaxUint32, "another")
	w.put(other, []byte("not an item"))
	w.expire()
	a.refuses()
	w.del(other)
	a.seals(2)
	if w.get(wrapName(math.MaxUint32, a.b.Recipient())) != nil {
		t.Fatal("a key was made at the read number")
	}
	a.rotates(3)
}

// A cached current generation whose key has ended and whose wraps are gone is read again: a seal and a Mac go to the line as the store
// has it.
func TestOwnWrapsCachedNumberIsReadAgain(t *testing.T) {
	w, a, _, two := line12(t)
	one, err := a.mac(conformance.PurposeMac, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.b.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeMac, Scope: "t1"})); err != nil {
		t.Fatal(err)
	}
	macWrap := "seal/wrap2/t1/" + conformance.PurposeMac + "/2/" + a.b.Recipient()
	a.b.DropCachedKey("t1", conformance.PurposeSeal, 2)
	a.b.DropCachedKey("t1", conformance.PurposeMac, 2)
	w.del(wrapName(2, a.b.Recipient()), macWrap)
	a.seals(1)
	if got, err := a.mac(conformance.PurposeMac, 0, false); err != nil || !bytes.Equal(got, one) {
		t.Fatalf("%v", err)
	}
	if w.get(wrapName(2, a.b.Recipient())) != nil || w.get(macWrap) != nil {
		t.Fatal("a key was made")
	}
	if err := a.open(two); reasonOf(err) != seal.ReasonOpen {
		t.Fatalf("%v", err)
	}
}

// When the line is listed with a generation at every look and its wrap is never there to open, a seal or a Mac that may make a key may be
// made again, every other call gets the answer of a key that is not there, and nothing is written. The first form, in which the listing
// opens nothing.
func TestOwnWrapsNoKeyAfterTheLastLook(t *testing.T) {
	w := newWorld(t, false)
	w.form = seal.WrapsFirstForm
	a := w.node(nil, 0)
	a.seals(1)
	if _, err := a.mac(conformance.PurposeMac, 0, false); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		purpose  string
		call     func(n *node) error
		looks    int64
		code     connect.Code
		reason   string
		noCreate bool
	}{
		"seal":                      {conformance.PurposeSeal, func(n *node) error { _, err := n.trySeal(); return err }, 4, connect.CodeUnavailable, seal.ReasonStale, false},
		"seal that may make no key": {conformance.PurposeSeal, func(n *node) error { _, err := n.trySeal(); return err }, 4, connect.CodePermissionDenied, seal.ReasonCreate, true},
		"mac":                       {conformance.PurposeMac, func(n *node) error { _, err := n.mac(conformance.PurposeMac, 0, false); return err }, 3, connect.CodeUnavailable, seal.ReasonStale, false},
		"mac that may make no key":  {conformance.PurposeMac, func(n *node) error { _, err := n.mac(conformance.PurposeMac, 0, false); return err }, 3, connect.CodePermissionDenied, seal.ReasonCreate, true},
		"existing mac":              {conformance.PurposeMac, func(n *node) error { _, err := n.mac(conformance.PurposeMac, 0, true); return err }, 3, connect.CodeFailedPrecondition, seal.ReasonCreate, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := w.node(a.keys, 0)
			n.noCreate.Store(c.noCreate)
			key := "seal/wrap/t1/" + c.purpose + "/1/" + a.b.Recipient()
			value := w.get(key)
			listings := 0
			var flip func()
			flip = func() { // the wrap goes after a look, and is back after the listing of the open
				if listings++; listings%2 == 1 {
					w.del(key)
				} else {
					w.put(key, value)
				}
				n.store.afterQuery.Store(&flip)
			}
			n.store.afterQuery.Store(&flip)
			err := c.call(n)
			if connect.CodeOf(err) != c.code || reasonOf(err) != c.reason {
				t.Fatalf("%v", err)
			}
			if q := n.store.queries.Load(); q != 2*c.looks || n.store.puts.Load() != 0 {
				t.Fatalf("%d listings, %d puts", q, n.store.puts.Load())
			}
		})
	}
}

// A floor makes no first key of a line where the rules let the call make none: a seal and a Mac.
func TestOwnWrapsFloorAsksTheRules(t *testing.T) {
	for _, purpose := range []string{conformance.PurposeSeal, conformance.PurposeMac} {
		w := newWorld(t, false)
		a := w.node(nil, 0)
		call := func(n *node) error {
			if purpose == conformance.PurposeMac {
				_, err := n.mac(purpose, 0, false)
				return err
			}
			_, err := n.trySeal()
			return err
		}
		if err := call(a); err != nil {
			t.Fatal(err)
		}
		w.macFloor = 3
		n := w.node(a.keys, 3)
		n.noCreate.Store(true)
		n.store.failWrite.Store(true) // the move to the floor fails, and the generation 1 that was read stays cached
		if err := call(n); reasonOf(err) != seal.ReasonStore {
			t.Fatalf("%s: %v", purpose, err)
		}
		n.store.failWrite.Store(false)
		if _, err := a.b.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t1"})); err != nil {
			t.Fatal(err)
		}
		n.store.puts.Store(0)
		err := call(n)
		if connect.CodeOf(err) != connect.CodePermissionDenied || reasonOf(err) != seal.ReasonCreate || n.store.puts.Load() != 0 {
			t.Fatalf("%s: %v, %d puts", purpose, err, n.store.puts.Load())
		}
	}
}

// In the first form a held generation counts for a move when it is at most 1024 above the number asked for. In the proven form every
// held generation counts.
func TestOwnWrapsFirstFormHeldFarAbove(t *testing.T) {
	// holds is an instance on which a line has the generations 1 and held, whose key it has held, and then has held no more.
	holds := func(form seal.WrapForm, held uint32, removeFirst bool) (*world, *node) {
		w := newWorld(t, false)
		w.form = form
		a := w.node(nil, 0)
		a.seals(1)
		value := w.node(a.keys, held).seals(held)
		if err := a.open(value); err != nil {
			t.Fatal(err)
		}
		kind := "wrap2"
		if form == seal.WrapsFirstForm {
			kind = "wrap"
		}
		name := func(g uint32) string {
			return fmt.Sprintf("seal/%s/t1/%s/%d/%s", kind, conformance.PurposeSeal, g, a.b.Recipient())
		}
		w.del(name(held))
		if removeFirst {
			w.del(name(1))
		}
		w.expire()
		return w, a
	}
	// A rotation from 1 asks for 2.
	for _, c := range []struct {
		form       seal.WrapForm
		held, want uint32
	}{
		{seal.WrapsFirstForm, 2 + 1024, 2 + 1024 + 1},
		{seal.WrapsFirstForm, 2 + 1025, 2},
		{seal.WrapsProven, 2 + 1025, 2 + 1025 + 1},
	} {
		_, a := holds(c.form, c.held, false)
		a.rotates(c.want)
	}
	// A line with no generation is asked for 1.
	for held, want := range map[uint32]uint32{1 + 1024: 1 + 1024 + 1, 1 + 1025: 1} {
		_, a := holds(seal.WrapsFirstForm, held, true)
		a.seals(want)
	}
}

// Calls at the same moment that raise a line to its floor make one generation: another call runs between the listing and the move.
func TestOwnWrapsOneGenerationForAFloor(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	a.seals(1)
	n := w.node(a.keys, 3)
	second := func() { n.seals(3) }
	first := func() { n.store.afterQuery.Store(&second) } // the listing that the raise itself reads
	n.store.afterQuery.Store(&first)
	n.seals(3)
	if w.get(wrapName(4, a.b.Recipient())) != nil {
		t.Fatal("two generations")
	}
}

// A cached generation below the floor is read again before the line is moved: a generation at the floor that another instance made is used.
func TestOwnWrapsFloorReadsTheLineAgain(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	a.seals(1)
	n := w.node(a.keys, 3)
	n.store.failWrite.Store(true) // the move fails, and the generation 1 that was read stays cached
	if _, err := n.trySeal(); reasonOf(err) != seal.ReasonStore {
		t.Fatalf("%v", err)
	}
	envl := w.node(a.keys, 3).seals(3)
	if err := n.open(envl); err != nil { // n holds the key of 3
		t.Fatal(err)
	}
	n.seals(3)
}

// One seal limit makes one generation, also with calls at the same moment: another call meets the limit between the listing of the first
// and its move.
func TestOwnWrapsOneGenerationForALimit(t *testing.T) {
	w := newWorld(t, false)
	w.limit = 2
	a := w.node(nil, 0)
	a.seals(1)
	a.seals(1)
	during := func() { a.seals(2) }
	a.store.afterQuery.Store(&during)
	a.seals(2)
	if a.store.afterQuery.Load() != nil || w.get(wrapName(3, a.b.Recipient())) != nil {
		t.Fatal("two generations")
	}
}

// Two rotations at the same moment make one generation.
func TestOwnWrapsOneGenerationForTwoRotations(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	a.seals(1)
	during := func() { a.rotates(2) }
	a.store.afterQuery.Store(&during)
	a.rotates(2)
}

// A call that moves a line, or acts on a mark, sees the line as the store has it, also when this instance has cached an older listing and
// another instance has moved the line since.
func TestOwnWrapsAMoveSeesTheNewerLine(t *testing.T) {
	// behind is an instance whose cached generation of the line is 1, and another instance that has moved the line to 3.
	behind := func(w *world) *node {
		a := w.node(nil, 0)
		a.seals(1)
		a.seals(1)
		b := w.node(a.keys, 0)
		b.rotates(2)
		b.rotates(3)
		return a
	}
	cases := map[string]func(w *world){
		"rotate": func(w *world) { behind(w).rotates(4) },
		"limit": func(w *world) {
			w.limit = 2
			behind(w).seals(3)
		},
		"floor": func(w *world) {
			a := w.node(nil, 0)
			a.seals(1)
			n := w.node(a.keys, 3)
			n.store.failWrite.Store(true) // the move fails, and the generation 1 that was read stays cached
			if _, err := n.trySeal(); reasonOf(err) != seal.ReasonStore {
				w.t.Fatalf("%v", err)
			}
			n.store.failWrite.Store(false)
			b := w.node(a.keys, 3)
			b.seals(3)
			b.rotates(4)
			n.seals(4)
		},
		"mark": func(w *world) {
			a := behind(w)
			res, err := a.b.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t1", Generation: 3}))
			if err != nil || res.Msg.GetGeneration() != 4 {
				w.t.Fatalf("%d, %v", res.Msg.GetGeneration(), err)
			}
		},
		// The key of the cached generation ends before the cached generation does, so that it is opened again, with its mark.
		"seal under a mark": func(w *world) {
			a := w.node(nil, 0)
			a.seals(1)
			old := a.seals(1)
			a.rotates(2)
			value := a.seals(2)
			n := w.node(a.keys, 0)
			if err := n.open(value); err != nil || n.open(old) != nil {
				w.t.Fatal(err)
			}
			w.advance(seal.DefaultCacheTTL * 2 / 3)
			n.seals(2)
			a.mark(2)
			w.advance(seal.DefaultCacheTTL / 2)
			n.seals(3)
		},
	}
	for name, run := range cases {
		for _, form := range []seal.WrapForm{seal.WrapsProven, seal.WrapsFirstForm} {
			t.Run(fmt.Sprintf("%s/%v", name, form), func(t *testing.T) {
				w := newWorld(t, false)
				w.form = form
				run(w)
			})
		}
	}
}

// The read that those calls use does not answer from the cache. The moment between its forgetting of the cached generation and its reading
// of the store cannot be put in a fixed order, because no store call lies between them: this checks the property instead.
func TestOwnWrapsMoveReadsPastTheCache(t *testing.T) {
	for _, form := range []seal.WrapForm{seal.WrapsProven, seal.WrapsFirstForm} {
		w := newWorld(t, false)
		w.form = form
		a := w.node(nil, 0)
		a.seals(1)
		a.rotates(2)
		g, err := a.b.ReadPastTheCache(context.Background(), "t1", conformance.PurposeSeal, 1)
		if err != nil || g != 2 {
			t.Fatalf("%v: %d, %v", form, g, err)
		}
	}
}

// A line with no generation at all, of which this instance has held keys, starts above them. An instance that has held none starts at 1.
func TestOwnWrapsLineWithNoGeneration(t *testing.T) {
	w, a, _, _ := line12(t)
	w.del(wrapName(1, a.b.Recipient()), wrapName(2, a.b.Recipient()))
	a.b.Forget()
	a.seals(3)
	a.rotates(4)
	w.del(wrapName(3, a.b.Recipient()), wrapName(4, a.b.Recipient()))
	w.node(a.keys, 0).seals(1)
}

// A mark that does not decode counts as a mark: a new generation passes over its number, and seals under it are refused.
func TestOwnWrapsMarkThatDoesNotDecode(t *testing.T) {
	w, a, _, _ := line12(t)
	mark := func(g uint32) {
		w.put("seal/mark2/t1/"+conformance.PurposeSeal+"/"+strconv.FormatUint(uint64(g), 10), []byte{0xff})
	}
	mark(3)
	a.rotates(4)
	mark(4)
	w.expire()
	if _, err := a.trySeal(); connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != seal.ReasonCompromised {
		t.Fatalf("%v", err)
	}
	if w.get(wrapName(3, a.b.Recipient())) != nil {
		t.Fatal("a wrap of the marked number")
	}
}

// A marked number that the caller names gets no key over an item either, and a mark that cannot be read is no absent mark.
func TestOwnWrapsMarkedNumberOfTheCallerWithAnItem(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	mark, err := proto.Marshal(&sealv1alpha1.GenerationMark{Compromised: true})
	if err != nil {
		t.Fatal(err)
	}
	key := "seal/wrap2/t1/" + conformance.PurposeEpoch + "/7/" + a.b.Recipient()
	w.put(key, []byte("not an item"))
	a.store.failMarks.Store(true)
	if _, err := a.mac(conformance.PurposeEpoch, 7, false); reasonOf(err) != seal.ReasonStore {
		t.Fatalf("with a mark that cannot be read: %v", err)
	}
	a.store.failMarks.Store(false)
	w.put("seal/mark2/t1/"+conformance.PurposeEpoch+"/7", mark)
	if _, err := a.mac(conformance.PurposeEpoch, 7, false); connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != seal.ReasonCompromised {
		t.Fatalf("%v", err)
	}
	if !bytes.Equal(w.get(key), []byte("not an item")) {
		t.Fatal("the item was written over")
	}
}

// When a generation is passed over and the key of the one below is already cached, the mark of that one is read before it is used: a mark
// written since it was cached holds, and a read that fails refuses.
func TestOwnWrapsMarkOfACachedKeyBelow(t *testing.T) {
	w, a, one, _ := line12(t) // the key of 2 is cached from now
	w.advance(seal.DefaultCacheTTL * 2 / 3)
	a.b.DropCachedKey("t1", conformance.PurposeSeal, 1)
	if err := a.open(one); err != nil { // the key of 1 is cached for longer, with no mark
		t.Fatal(err)
	}
	w.node(a.keys, 0).mark(1)
	w.advance(seal.DefaultCacheTTL * 2 / 5) // the key of 2 and the current generation have ended
	w.put(wrapName(2, a.b.Recipient()), []byte("not an item"))
	a.store.failMarks.Store(true)
	if _, err := a.trySeal(); reasonOf(err) != seal.ReasonStore {
		t.Fatalf("with a mark that cannot be read: %v", err)
	}
	a.store.failMarks.Store(false)
	if _, err := a.trySeal(); connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != seal.ReasonCompromised {
		t.Fatalf("%v", err)
	}
}

// A make reads the mark of its number first: when that read fails, no key is made.
func TestOwnWrapsMarkThatCannotBeRead(t *testing.T) {
	w := newWorld(t, false)
	a := w.node(nil, 0)
	a.store.failMarks.Store(true)
	if _, err := a.trySeal(); reasonOf(err) != seal.ReasonStore {
		t.Fatalf("%v", err)
	}
	if w.get(wrapName(1, a.b.Recipient())) != nil || a.store.puts.Load() != 0 {
		t.Fatal("a key was made")
	}
	a.store.failMarks.Store(false)
	a.seals(1)
}

// A seal from the cache reads no item.
func TestOwnWrapsSealFromTheCacheReadsNothing(t *testing.T) {
	_, a, _, _ := line12(t)
	before := a.store.gets.Load()
	for range 5 {
		a.seals(2)
	}
	if n := a.store.gets.Load() - before; n != 0 {
		t.Fatalf("%d reads", n)
	}
}

// twoNodes is A and B with generations 1 and 2, each own wrap made by its holder, and the key of 2 in A's cache.
func twoNodes(t *testing.T) (w *world, a, b *node, two []byte) {
	t.Helper()
	w = newWorld(t, true)
	a, b = w.node(nil, 0), w.node(nil, 0)
	w.list = []*ecdh.PublicKey{a.b.WrappingKey(), b.b.WrappingKey()}
	a.seals(1)
	a.rotates(2)
	a.rewrap(false)
	b.rewrap(false)
	a.seals(2)
	two = b.seals(2)
	return w, a, b, two
}

// replaceWrap puts an item that does not open in the place of A's wrap of 2.
func replaceWrap(t *testing.T, w *world, a, b *node, how string) []byte {
	t.Helper()
	key := wrapName(2, a.b.Recipient())
	item := &sealv1alpha1.DataKeyWrap{}
	if err := proto.Unmarshal(w.get(key), item); err != nil {
		t.Fatal(err)
	}
	switch how {
	case "not an item":
		w.put(key, []byte("not an item"))
		return []byte("not an item")
	case "other ephemeral, maker A":
		other := &sealv1alpha1.DataKeyWrap{}
		if err := proto.Unmarshal(w.get(wrapName(1, a.b.Recipient())), other); err != nil {
			t.Fatal(err)
		}
		item.EphemeralPublic = other.EphemeralPublic
	case "same ephemeral, maker A":
		item.WrappedKey[0] ^= 1
	case "same ephemeral, maker B":
		item.WrappedKey[0] ^= 1
		item.Maker = b.b.Recipient()
	}
	v, err := proto.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	w.put(key, v)
	return v
}

var replacements = []string{"not an item", "other ephemeral, maker A", "same ephemeral, maker A", "same ephemeral, maker B"}

// Ten rounds of both passes on both instances, within the cache's time to live: no pass writes over an item that does not open with a key it
// holds, whatever the item names, and A tells its host once.
func TestOwnWrapsUnprovenTenRounds(t *testing.T) {
	for _, how := range replacements {
		t.Run(how, func(t *testing.T) {
			w, a, b, _ := twoNodes(t)
			item := replaceWrap(t, w, a, b, how)
			a.seals(2) // from the cache: nothing is read, nothing is told
			if a.untrusted.Load() != 0 {
				t.Fatal("told before a pass")
			}
			a.store.puts.Store(0)
			b.store.puts.Store(0)
			for range 10 {
				for _, n := range []*node{a, b} {
					n.rewrap(false)
					n.rewrap(true)
				}
			}
			if p, q := a.store.puts.Load(), b.store.puts.Load(); p != 0 || q != 0 || a.store.deletes.Load()+b.store.deletes.Load() != 0 {
				t.Fatalf("writes: %d, %d", p, q)
			}
			if a.untrusted.Load() != 1 || b.untrusted.Load() != 0 {
				t.Fatalf("facts: %d, %d", a.untrusted.Load(), b.untrusted.Load())
			}
			if !bytes.Equal(w.get(wrapName(2, a.b.Recipient())), item) {
				t.Fatal("the item was written again")
			}
		})
	}
}

// One pass is enough to tell, and the next seal of A is refused at the same generation.
func TestOwnWrapsUnprovenAPassTellsAndSealRefuses(t *testing.T) {
	for _, how := range replacements {
		t.Run(how, func(t *testing.T) {
			w, a, b, _ := twoNodes(t)
			replaceWrap(t, w, a, b, how)
			a.rewrap(false)
			if a.untrusted.Load() != 1 {
				t.Fatalf("%d facts", a.untrusted.Load())
			}
			a.refuses()
			b.seals(2)
		})
	}
}

// After A's cache ends a seal and an open of generation 2 are unavailable with reason wrap. Removing the item and a pass of B repair it,
// and the next call sees the repair. A new instance with the same item refuses too.
func TestOwnWrapsUnprovenAfterTheCacheEnds(t *testing.T) {
	w, a, b, two := twoNodes(t)
	replaceWrap(t, w, a, b, "other ephemeral, maker A")
	w.expire()
	a.refuses()
	a.refuses()
	if err := a.open(two); connect.CodeOf(err) != connect.CodeUnavailable || reasonOf(err) != seal.ReasonWrap {
		t.Fatalf("%v", err)
	}
	w.node(a.keys, 0).refuses()
	if a.untrusted.Load() != 1 {
		t.Fatalf("%d facts", a.untrusted.Load())
	}
	w.del(wrapName(2, a.b.Recipient()))
	b.rewrap(false)
	a.seals(2)
	if err := a.open(two); err != nil {
		t.Fatal(err)
	}
}

// A current generation read again refuses at once when the wrap of this instance is not the one its cached key came from.
func TestOwnWrapsUnprovenBesideACachedKey(t *testing.T) {
	w, a, b, two := twoNodes(t)
	w.advance(seal.DefaultCacheTTL * 2 / 3)
	a.b.DropCachedKey("t1", conformance.PurposeSeal, 2)
	if err := a.open(two); err != nil { // the key of 2 now lives longer than the current generation
		t.Fatal(err)
	}
	replaceWrap(t, w, a, b, "not an item")
	w.advance(seal.DefaultCacheTTL * 2 / 5)
	a.refuses()
	if a.untrusted.Load() != 1 {
		t.Fatalf("%d facts", a.untrusted.Load())
	}
}

// A refused seal and a refused Mac look at the line twice and no more, and the refused generation is not cached: the next call does the
// same.
func TestOwnWrapsCostOfARefusal(t *testing.T) {
	w := newWorld(t, true)
	a, b := w.node(nil, 0), w.node(nil, 0)
	w.list = []*ecdh.PublicKey{a.b.WrappingKey(), b.b.WrappingKey()}
	a.seals(1)
	if _, err := a.mac(conformance.PurposeMac, 0, false); err != nil {
		t.Fatal(err)
	}
	w.put(wrapName(1, a.b.Recipient()), []byte("not an item"))
	w.put("seal/wrap2/t1/"+conformance.PurposeMac+"/1/"+a.b.Recipient(), []byte("not an item"))
	w.expire()
	cost := func(call func()) (int64, int64) {
		q, g := a.store.queries.Load(), a.store.gets.Load()
		call()
		return a.store.queries.Load() - q, a.store.gets.Load() - g
	}
	mac := func() {
		t.Helper()
		if _, err := a.mac(conformance.PurposeMac, 0, false); connect.CodeOf(err) != connect.CodeUnavailable || reasonOf(err) != seal.ReasonWrap {
			t.Fatalf("a Mac that is to be refused: %v", err)
		}
	}
	for name, call := range map[string]func(){"seal": a.refuses, "mac": mac} {
		for range 2 {
			if q, g := cost(call); q != 2 || g != 4 {
				t.Fatalf("%s: %d listings, %d reads", name, q, g)
			}
		}
	}
}

// A Mac follows the line back when nothing but this instance's own item of 2 is or was there: it answers the hash of generation 1. With
// a peer's wrap of 2 beside the own one, which does not open or is not there, it is refused.
func TestOwnWrapsExistingMac(t *testing.T) {
	for name, c := range map[string]struct{ peers, replaced bool }{
		"removed, alone":           {false, false},
		"not opening, alone":       {false, true},
		"not opening, with a peer": {true, true},
		"removed, with a peer":     {true, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, c.peers)
			a := w.node(nil, 0)
			if c.peers {
				w.list = []*ecdh.PublicKey{a.b.WrappingKey(), w.node(nil, 0).b.WrappingKey()}
			}
			mac := func(existing bool) ([]byte, error) { return a.mac(conformance.PurposeMac, 0, existing) }
			one, err := mac(false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.b.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: conformance.PurposeMac, Scope: "t1"})); err != nil {
				t.Fatal(err)
			}
			if two, err := mac(false); err != nil || bytes.Equal(one, two) {
				t.Fatalf("no new key: %v", err)
			}
			key := "seal/wrap2/t1/" + conformance.PurposeMac + "/2/" + a.b.Recipient()
			if c.replaced {
				w.put(key, []byte("not an item"))
			} else {
				w.del(key)
			}
			w.expire()
			got, err := mac(true)
			if c.peers {
				if reasonOf(err) != seal.ReasonWrap {
					t.Fatalf("%v", err)
				}
			} else if err != nil || !bytes.Equal(got, one) {
				t.Fatalf("%v", err)
			}
		})
	}
}

// Rotate passes over the refused number and gives both instances a good generation 3. So does a MinGeneration above it, and not one equal
// to it.
func TestOwnWrapsUnprovenPassedOver(t *testing.T) {
	t.Run("rotate", func(t *testing.T) {
		w, a, b, _ := twoNodes(t)
		replaceWrap(t, w, a, b, "not an item")
		a.rotates(3)
		a.seals(3)
		w.expire()
		b.seals(3)
	})
	t.Run("floor", func(t *testing.T) {
		w, a, b, _ := twoNodes(t)
		replaceWrap(t, w, a, b, "not an item")
		w.node(a.keys, 2).refuses()
		w.node(a.keys, 3).seals(3)
	})
}

// On a line with one generation, an own item that does not open beside a peer's wrap is refused too: no second generation is made.
func TestOwnWrapsUnprovenOnlyGeneration(t *testing.T) {
	w := newWorld(t, true)
	a, b := w.node(nil, 0), w.node(nil, 0)
	w.list = []*ecdh.PublicKey{a.b.WrappingKey(), b.b.WrappingKey()}
	a.seals(1)
	w.put(wrapName(1, a.b.Recipient()), []byte("not an item"))
	w.expire()
	a.refuses()
	b.seals(1)
}
