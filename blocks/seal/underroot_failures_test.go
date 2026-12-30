package seal_test

import (
	"context"
	"crypto/ecdh"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

// The data keys under the root when something is wrong: a slow or silent root, items that do not open, a policy that refuses.

const rootPurpose = conformance.PurposeSeal

// told counts the untrusted and the refusal events of a block.
type told struct {
	mu                 sync.Mutex
	untrusted, refused int
}

func (c *told) observe(_ context.Context, ev seal.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch ev.Action {
	case seal.EventUntrusted:
		c.untrusted++
	case seal.EventRefuse:
		c.refused++
	}
}

func (c *told) counts() (untrusted, refused int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.untrusted, c.refused
}

// junk is an item of the known form whose blob the root does not open.
func junk(t *testing.T) []byte {
	t.Helper()
	v, err := proto.Marshal(&sealv1alpha1.RootDataKey{Form: 1, Blob: []byte(strings.Repeat("j", 60))})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *env) sealGeneration(t *testing.T, scope string, want uint32) {
	t.Helper()
	_, g, err := e.sealAt(rootPurpose, scope)
	if err != nil || g != want {
		t.Fatalf("seal: generation %d, %v; want %d", g, err, want)
	}
}

// sealWithin seals with a deadline of its own.
func (e *env) sealWithin(d time.Duration, scope string) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	_, err := e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: rootPurpose, Scope: scope, Address: []string{"a"}, Plaintext: []byte("v")}))
	return err
}

func TestUnderRootASlowMakeHoldsNobodyElse(t *testing.T) {
	e := startU(t, setup{})
	entered, release := e.keys.root.holdSlow()
	defer release()
	first := make(chan error, 1)
	go func() { _, _, err := e.sealAt(rootPurpose, "slow"); first <- err }()
	<-entered
	if err := e.sealWithin(5*time.Second, "other"); err != nil {
		t.Fatalf("another scope waits for the slow one: %v", err)
	}
	began := time.Now()
	err := e.sealWithin(200*time.Millisecond, "slow")
	if connect.CodeOf(err) != connect.CodeDeadlineExceeded || time.Since(began) > 5*time.Second {
		t.Fatalf("a caller of the same key left after %s with %v", time.Since(began), err)
	}
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

func TestUnderRootASilentRootIsUnavailable(t *testing.T) {
	c := &told{}
	e := startU(t, setup{observe: c.observe})
	envl, _, err := e.sealAt(rootPurpose, "s")
	if err != nil {
		t.Fatal(err)
	}
	e.block.Forget()
	e.block.SetBound(200 * time.Millisecond)
	_, release := e.keys.root.hold()
	defer release()
	// The callers have no deadline of their own.
	wantRefusal(t, "an open", e.openAt(rootPurpose, "s", envl), connect.CodeUnavailable, seal.ReasonRoot, "")
	_, slow := e.keys.root.holdSlow()
	defer slow()
	_, _, err = e.sealAt(rootPurpose, "slow")
	wantRefusal(t, "a make", err, connect.CodeUnavailable, seal.ReasonRoot, "")
	if _, refused := c.counts(); refused != 2 {
		t.Fatalf("%d refusals told, want 2", refused)
	}
}

func TestUnderRootAFarItemIsPassedOver(t *testing.T) {
	c := &told{}
	var mu sync.Mutex
	passed := 0
	e := startU(t, setup{observe: func(ctx context.Context, ev seal.Event) {
		if ev.Action == seal.EventWarning && ev.Reason == seal.WarningPassedOver {
			mu.Lock()
			passed++
			mu.Unlock()
		}
		c.observe(ctx, ev)
	}})
	e.sealGeneration(t, "s", 1)
	macBefore, _ := e.macOf(t, "s")
	e.items.put(rootItem("s", rootPurpose, 9000), junk(t))
	e.items.put(rootItem("s", conformance.PurposeMac, 9000), junk(t))
	e.block.Forget()
	e.sealGeneration(t, "s", 1)
	e.sealGeneration(t, "s", 1)
	if macAfter, _ := e.macOf(t, "s"); string(macAfter) != string(macBefore) {
		t.Fatal("the keyed hash moved to another key")
	}
	mu.Lock()
	defer mu.Unlock()
	if untrusted, _ := c.counts(); untrusted != 0 || passed != 2 {
		t.Fatalf("the host was told %d and %d times, want each item once as passed over", untrusted, passed)
	}
	// A rotation takes the first free number above the current one.
	if g, err := e.rotate("s"); err != nil || g != 2 {
		t.Fatalf("rotate: %d, %v", g, err)
	}
	e.sealGeneration(t, "s", 2)
}

func TestUnderRootARotationPassesOverTakenAndMarkedNumbers(t *testing.T) {
	e := startU(t, setup{})
	e.sealGeneration(t, "s", 1)
	mark, err := proto.Marshal(&sealv1alpha1.GenerationMark{Compromised: true})
	if err != nil {
		t.Fatal(err)
	}
	e.items.put(rootItem("s", rootPurpose, 2), junk(t))
	e.items.put("seal/rootmark/s/"+rootPurpose+"/3", mark)
	if g, err := e.rotate("s"); err != nil || g != 4 {
		t.Fatalf("rotate: %d, %v; want 4", g, err)
	}
	e.sealGeneration(t, "s", 4)

	// A line of which nothing opens: Seal refuses, and so does a rotation of a process that has not had the line. A least generation
	// is the way out.
	e.items.put(rootItem("only", rootPurpose, 1), junk(t))
	_, _, err = e.sealAt(rootPurpose, "only")
	wantRefusal(t, "nothing opens", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	_, err = e.rotate("only")
	wantRefusal(t, "rotate", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	planned := conformance.Purposes()
	for i := range planned {
		if planned[i].Name == rootPurpose {
			planned[i].MinGeneration = 1
		}
	}
	other := startU(t, setup{items: e.items, keys: e.keys, purposes: planned})
	if g, err := other.rotate("only"); err != nil || g != 2 {
		t.Fatalf("rotate: %d, %v", g, err)
	}
	other.sealGeneration(t, "only", 2)
}

func TestUnderRootOnlySoManyItemsArePassedOver(t *testing.T) {
	e := startU(t, setup{})
	e.sealGeneration(t, "s", 1)
	for g := 2; g <= 40; g++ {
		e.items.put(rootItem("s", rootPurpose, g), junk(t))
	}
	e.block.Forget()
	// A seal asks the root about 32 of them and is refused; the next goes on to the generation that opens. A rotation of a process that
	// has had it makes one above them.
	_, _, err := e.sealAt(rootPurpose, "s")
	wantRefusal(t, "the first call", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	e.sealGeneration(t, "s", 1)
	if g, err := e.rotate("s"); err != nil || g != 41 {
		t.Fatalf("rotate: %d, %v; want 41", g, err)
	}
	// A process that has not had the line does not rotate past so many.
	other := startU(t, setup{items: e.items, keys: e.keys})
	for g := 41; g <= 60; g++ {
		other.items.put(rootItem("s", rootPurpose, g), junk(t))
	}
	_, err = other.rotate("s")
	wantRefusal(t, "rotate", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
}

func TestUnderRootAKeyTheStoreDoesNotAnswerForIsNotPassedOver(t *testing.T) {
	e := startU(t, setup{})
	e.sealGeneration(t, "s", 1)
	if _, err := e.rotate("s"); err != nil {
		t.Fatal(err)
	}
	e.block.Forget()
	e.keys.root.away.Store(2)
	_, _, err := e.sealAt(rootPurpose, "s")
	wantRefusal(t, "the root is away for the newest", err, connect.CodeUnavailable, seal.ReasonRoot, "")
	e.keys.root.away.Store(0)
	e.keys.root.denied.Store(true)
	_, _, err = e.sealAt(rootPurpose, "s")
	wantRefusal(t, "the root refuses the block", err, connect.CodeUnavailable, seal.ReasonDenied, "")
	e.keys.root.denied.Store(false)
	e.sealGeneration(t, "s", 2)
}

func TestUnderRootAKeyIsOpenedOnceBeforeItIsStored(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(*root)
		code    connect.Code
		reason  string
	}{
		"the root may not decrypt":  {func(r *root) { r.denied.Store(true) }, connect.CodeUnavailable, seal.ReasonDenied},
		"the blob opens to another": {func(r *root) { r.forged.Store(true) }, connect.CodeFailedPrecondition, seal.ReasonBlob},
	} {
		e := startU(t, setup{})
		c.arrange(&e.keys.root)
		_, _, err := e.sealAt(rootPurpose, "s")
		wantRefusal(t, name, err, c.code, c.reason, "")
		if got := e.items.keysWith("seal/rootkey/"); len(got) != 0 {
			t.Fatalf("%s: a key that was never shown to open was stored: %q", name, got)
		}
	}
	e := startU(t, setup{})
	e.sealGeneration(t, "s", 1)
	if gen, dec := e.keys.root.generateN.Load(), e.keys.root.decryptN.Load(); gen != 1 || dec != 1 {
		t.Fatalf("a new key took %d GenerateDataKey and %d Decrypt, want one of each", gen, dec)
	}
}

func TestUnderRootABlobThatIsTooLongIsNotSent(t *testing.T) {
	e := startU(t, setup{})
	v, err := proto.Marshal(&sealv1alpha1.RootDataKey{Form: 1, Blob: make([]byte, seal.MaxWrappedBlob+1)})
	if err != nil {
		t.Fatal(err)
	}
	e.items.put(rootItem("s", rootPurpose, 1), v)
	_, _, err = e.sealAt(rootPurpose, "s")
	wantRefusal(t, "seal", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
	if n := e.keys.root.decryptN.Load(); n != 0 {
		t.Fatalf("the root was asked %d times", n)
	}
}

func TestUnderRootBytesThatDidNotOpenAreNotAskedAgain(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	later := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); now = now.Add(d) }
	e := startU(t, setup{now: clock, ttl: time.Hour})
	e.items.put(rootItem("s", rootPurpose, 1), junk(t))
	asked := func(when string, want int64) {
		t.Helper()
		if _, _, err := e.sealAt(rootPurpose, "s"); err == nil {
			t.Fatal("sealed")
		}
		if n := e.keys.root.decryptN.Load(); n != want {
			t.Fatalf("%s: the root was asked %d times in all, want %d", when, n, want)
		}
	}
	for range 20 {
		asked("at first", 1)
	}
	later(59 * time.Second)
	asked("within a minute", 1)
	later(48 * time.Hour)
	asked("two days later", 1)
	e.block.Forget()
	asked("after Forget", 2)
}

// A generation that the root did not open stays closed for the process: the root is asked about it once, however often the block is
// called and however long it runs. When the root was set up wrongly for a while, Forget is the way back without a restart.
func TestUnderRootAnInstanceThatDidNotOpenWaitsUntilForget(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := startU(t, setup{now: clock})
	e.sealGeneration(t, "s", 1)
	if _, err := e.rotate("s"); err != nil {
		t.Fatal(err)
	}
	e.keys.root.shut.Store(2)
	e.block.Forget()
	asked := e.keys.root.decryptN.Load()
	refused := func(when string) {
		t.Helper()
		_, _, err := e.sealAt(rootPurpose, "s")
		wantRefusal(t, when, err, connect.CodeUnavailable, seal.ReasonRotate, "")
	}
	for range 20 {
		refused("shut")
	}
	// Once for the item that does not open and once for the one below it.
	if n := e.keys.root.decryptN.Load() - asked; n != 2 {
		t.Fatalf("20 seals asked the root %d times, want 2", n)
	}
	e.keys.root.shut.Store(0)
	mu.Lock()
	now = now.Add(48 * time.Hour)
	mu.Unlock()
	refused("open again, two days later")
	e.block.Forget()
	e.sealGeneration(t, "s", 2)
}

func TestUnderRootAKeyFallenBackToIsReadWithItsMark(t *testing.T) {
	a := startU(t, setup{})
	b := startU(t, setup{items: a.items, keys: a.keys})
	old, _, err := b.sealAt(rootPurpose, "s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: rootPurpose, Scope: "s"})); err != nil {
		t.Fatal(err)
	}
	// a holds generation 1, read before it was marked, and has not had generation 2.
	if err := a.openAt(rootPurpose, "s", old); err != nil {
		t.Fatal(err)
	}
	if _, err := b.client.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: rootPurpose, Scope: "s", Generation: 1})); err != nil {
		t.Fatal(err)
	}
	a.items.put(rootItem("s", rootPurpose, 2), junk(t))
	a.block.DropCachedKey("s", rootPurpose, 2)
	_, g, err := a.sealAt(rootPurpose, "s")
	if err == nil {
		t.Fatalf("sealed under generation %d, which is marked", g)
	}
	wantRefusal(t, "seal", err, connect.CodeFailedPrecondition, seal.ReasonCompromised, "")
}

func TestUnderRootALostMarkReadDoesNotHoldTheLine(t *testing.T) {
	e := startU(t, setup{})
	// The bound is also that of the calls that must succeed, so it is not so short that a busy machine meets it.
	e.block.SetBound(2 * time.Second)
	e.items.lostGet = make(chan struct{})
	part := "/rootmark/"
	e.items.loseGet.Store(&part)
	first := make(chan error, 1)
	// The first caller has no deadline of its own.
	go func() { _, _, err := e.sealAt(rootPurpose, "s"); first <- err }()
	<-e.items.lostGet
	if err := e.sealWithin(20*time.Second, "s"); err != nil {
		t.Fatalf("a caller of the same key: %v", err)
	}
	select {
	case err := <-first:
		wantRefusal(t, "the caller whose read was lost", err, connect.CodeUnavailable, seal.ReasonStore, "")
	case <-time.After(20 * time.Second):
		t.Fatal("the caller whose read was lost is still waiting")
	}
}

func TestAListOfRecipientsThatIsSlowerThanTheBoundIsUnavailable(t *testing.T) {
	for name, form := range map[string]seal.WrapForm{"first form": seal.WrapsFirstForm, "proven": seal.WrapsProven} {
		t.Run(name, func(t *testing.T) {
			var slow atomic.Bool
			var e *env
			e = start(t, setup{wraps: form, recipients: func(ctx context.Context) ([]*ecdh.PublicKey, error) {
				if slow.Load() {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return []*ecdh.PublicKey{e.block.WrappingKey()}, nil
			}})
			// The bound is also that of the call that must succeed, so it is not so short that a busy machine meets it.
			e.block.SetBound(2 * time.Second)
			slow.Store(true)
			// The caller has no deadline of its own.
			_, _, err := e.sealAt(rootPurpose, "s")
			wantRefusal(t, "seal", err, connect.CodeUnavailable, seal.ReasonRecipients, "")
			slow.Store(false)
			e.sealGeneration(t, "s", 1)
		})
	}
}

func TestUnderRootARotationElsewhereIsFoundAtTheNextCall(t *testing.T) {
	a := startU(t, setup{})
	b := startU(t, setup{items: a.items, keys: a.keys})
	a.sealGeneration(t, "s", 1)
	a.macOf(t, "s")
	b.sealGeneration(t, "s", 1)
	b.macOf(t, "s")
	for _, p := range []string{rootPurpose, conformance.PurposeMac} {
		a.items.put(rootItem("s", p, 1), junk(t))
		a.block.DropCachedKey("s", p, 1)
	}
	for _, p := range []string{rootPurpose, conformance.PurposeMac} {
		if _, err := b.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: p, Scope: "s"})); err != nil {
			t.Fatal(err)
		}
	}
	a.sealGeneration(t, "s", 2)
	a.macOf(t, "s")
}

func TestUnderRootAnEraseThatFailsIsRepeated(t *testing.T) {
	e := startU(t, setup{})
	envl, _, err := e.sealAt(rootPurpose, "s")
	if err != nil {
		t.Fatal(err)
	}
	erase := func() (uint32, error) {
		res, err := e.client.Erase(context.Background(), connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "s", Purposes: []string{rootPurpose}}))
		if err != nil {
			return 0, err
		}
		return res.Msg.GetWraps(), nil
	}
	for _, prefix := range []string{"/rootkey/", "/rootcount/", "/rootmark/"} {
		e.items.failQuery.Store(&prefix)
		_, err = erase()
		wantRefusal(t, prefix, err, connect.CodeUnavailable, seal.ReasonStore, "")
	}
	e.items.failQuery.Store(nil)
	if _, err := erase(); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"seal/rootkey/", "seal/rootcount/", "seal/rootmark/"} {
		if got := e.items.keysWith(prefix); len(got) != 0 {
			t.Fatalf("after the repeat the store holds %q", got)
		}
	}
	wantRefusal(t, "open", e.openAt(rootPurpose, "s", envl), connect.CodePermissionDenied, seal.ReasonOpen, "")
}
