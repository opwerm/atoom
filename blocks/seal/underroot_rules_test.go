package seal_test

// What holds of the data keys under the root as of the wrapped ones: which numbers a move takes, what a cached key counts for and what the
// host is warned of.

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// A number that the process has taken counts when the line has no item any more: a rotation goes on above it, and the lower line is told.
func TestUnderRootATakenNumberCountsAndALowerOneIsTold(t *testing.T) {
	var mu sync.Mutex
	var warned []string
	a := startU(t, setup{observe: func(_ context.Context, e seal.Event) {
		if e.Action == seal.EventWarning {
			mu.Lock()
			warned = append(warned, e.Reason)
			mu.Unlock()
		}
	}})
	purposes := conformance.Purposes()
	for i := range purposes {
		if purposes[i].Name == rootPurpose {
			purposes[i].MinGeneration = 3000
		}
	}
	// Another instance with a least generation far above what the first is asked for.
	floored := startU(t, setup{items: a.items, keys: a.keys, purposes: purposes})
	_, _, err := floored.sealAt(rootPurpose, "s")
	wantRefusal(t, "a seal before the rotation", err, connect.CodeUnavailable, seal.ReasonRotate, "")
	if rotated, err := floored.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: rootPurpose, Scope: "s"})); err != nil || rotated.Msg.GetGeneration() != 3001 {
		t.Fatalf("%v, %v", rotated, err)
	}
	if _, g, err := a.sealAt(rootPurpose, "s"); err != nil || g != 3001 {
		t.Fatalf("generation %d, %v", g, err)
	}
	a.items.remove(rootItem("s", rootPurpose, 3001))
	res, err := a.client.Rotate(context.Background(), connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: rootPurpose, Scope: "s"}))
	if err != nil {
		t.Fatal(err)
	}
	if g := res.Msg.GetGeneration(); g != 3002 {
		t.Fatalf("rotated to %d, want 3002", g)
	}
	mu.Lock()
	defer mu.Unlock()
	// The generation that a started from, none being near it, is told as passed over; then the lower line.
	if !slices.Equal(warned, []string{seal.WarningPassedOver, seal.WarningLower}) {
		t.Fatalf("warnings %q", warned)
	}
}

func TestUnderRootACachedKeyCountsOnlyWhileItsItemIsStored(t *testing.T) {
	e := startU(t, setup{})
	ctx := context.Background()
	if _, _, err := e.sealAt(rootPurpose, "s"); err != nil {
		t.Fatal(err)
	}
	key := rootItem("s", rootPurpose, 1)
	held := func(want bool) {
		t.Helper()
		got, _, err := e.block.HeldKey(ctx, "s", rootPurpose, 1)
		if err != nil || got != want {
			t.Fatalf("held %v, %v; want %v", got, err, want)
		}
	}
	held(true)
	e.items.put(key, junk(t))
	held(false)
	e.items.remove(key)
	held(false)
}

// manual is a clock that a test moves.
type manual struct {
	mu  sync.Mutex
	now time.Time
}

func (m *manual) read() time.Time { m.mu.Lock(); defer m.mu.Unlock(); return m.now }

func (m *manual) advance(d time.Duration) { m.mu.Lock(); defer m.mu.Unlock(); m.now = m.now.Add(d) }

// A key that an open brought into the cache late in the time of the current generation outlives it. When the line is read again, the key
// counts only while the store holds the item it came from.
func TestUnderRootACachedKeyThatOutlivesTheCurrentGeneration(t *testing.T) {
	t.Run("the line erased and made again elsewhere", func(t *testing.T) {
		clock := &manual{now: time.Unix(1_800_000_000, 0)}
		a := startU(t, setup{now: clock.read})
		b := startU(t, setup{items: a.items, keys: a.keys, now: clock.read})
		old, _, err := b.sealAt(rootPurpose, "s")
		if err != nil {
			t.Fatal(err)
		}
		a.sealGeneration(t, "s", 1)
		clock.advance(seal.DefaultCacheTTL * 9 / 10)
		a.block.DropCachedKey("s", rootPurpose, 1)
		if err := a.openAt(rootPurpose, "s", old); err != nil {
			t.Fatal(err)
		}
		erase := &sealv1alpha1.EraseRequest{Scope: "s", Purposes: []string{rootPurpose}}
		if _, err := b.client.Erase(context.Background(), connect.NewRequest(erase)); err != nil {
			t.Fatal(err)
		}
		// A process that has not had the line makes it again at 1.
		startU(t, setup{items: a.items, keys: a.keys, now: clock.read}).sealGeneration(t, "s", 1)
		// a's current generation has ended, its key 1 has not.
		clock.advance(seal.DefaultCacheTTL / 5)
		for range 3 {
			envl, g, err := a.sealAt(rootPurpose, "s")
			if err != nil || g != 1 {
				t.Fatalf("seal: generation %d, %v", g, err)
			}
			if err := b.openAt(rootPurpose, "s", envl); err != nil {
				t.Fatalf("sealed under the erased key: %v", err)
			}
		}
	})
	t.Run("the item written over", func(t *testing.T) {
		clock := &manual{now: time.Unix(1_800_000_000, 0)}
		c := &told{}
		a := startU(t, setup{now: clock.read, observe: c.observe})
		old, _, err := a.sealAt(rootPurpose, "s")
		if err != nil {
			t.Fatal(err)
		}
		clock.advance(seal.DefaultCacheTTL * 9 / 10)
		a.block.DropCachedKey("s", rootPurpose, 1)
		if err := a.openAt(rootPurpose, "s", old); err != nil {
			t.Fatal(err)
		}
		a.items.put(rootItem("s", rootPurpose, 1), junk(t))
		clock.advance(seal.DefaultCacheTTL / 5)
		_, _, err = a.sealAt(rootPurpose, "s")
		wantRefusal(t, "seal", err, connect.CodeFailedPrecondition, seal.ReasonBlob, "")
		if untrusted, _ := c.counts(); untrusted != 1 {
			t.Fatalf("the host was told %d times", untrusted)
		}
	})
}

// The read of a line that drops a key for its new mark does not wait for a call that is using the key.
func TestUnderRootAKeyInUseThatIsMarkedDoesNotHoldTheLine(t *testing.T) {
	a := startU(t, setup{limit: 100, reserve: 1})
	b := startU(t, setup{items: a.items, keys: a.keys, limit: 100, reserve: 1})
	old, _, err := b.sealAt(rootPurpose, "s")
	if err != nil {
		t.Fatal(err)
	}
	// a holds key 1, read before it was marked.
	if err := a.openAt(rootPurpose, "s", old); err != nil {
		t.Fatal(err)
	}
	at, release := make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	hang := func(*storev1alpha1.TransactRequest) {
		if taken.CompareAndSwap(false, true) {
			close(at)
			<-release
		}
	}
	a.items.beforeTransact.Store(&hang)
	// The first call hangs in the store while it uses key 1: it reserves seals from the key's counter.
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, _, err := a.sealAt(rootPurpose, "s"); first <- err }()
	<-at
	free := sync.OnceFunc(func() { close(release) })
	defer free()
	mark := &sealv1alpha1.MarkCompromisedRequest{Purpose: rootPurpose, Scope: "s", Generation: 1}
	if _, err := b.client.MarkCompromised(context.Background(), connect.NewRequest(mark)); err != nil {
		t.Fatal(err)
	}
	a.items.put(rootItem("s", rootPurpose, 2), junk(t))
	a.block.ForgetGeneration("s", rootPurpose)
	go func() { _, _, err := a.sealAt(rootPurpose, "s"); second <- err }()
	select {
	case err := <-second:
		// The newest item does not open and the key below it is marked: the seal is refused, and at once.
		wantRefusal(t, "the second call", err, connect.CodeFailedPrecondition, seal.ReasonCompromised, "")
	case <-time.After(20 * time.Second):
		t.Fatal("the second call waits for the one that hangs")
	}
	free()
	if err := <-first; err != nil {
		t.Fatalf("the first call: %v", err)
	}
}
