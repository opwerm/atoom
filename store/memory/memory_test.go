package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/common/refusal"
	"atoom.id/driver"
	"atoom.id/socket"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/scoped/scopedtest"
)

// The contract itself is held by the conformance kit (tools/scripts/conformance-store.sh). These tests hold what only this driver does.

type bench struct {
	*Store
	c     storev1alpha1connect.ItemServiceClient
	clock time.Time // under the mutex of the store
}

func start(t *testing.T, o Options) *bench {
	t.Helper()
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{Store: s, clock: time.Now()}
	s.now = func() time.Time { return b.clock }
	s.Reset()
	hc, stop := socket.InProcess(s.Handler())
	t.Cleanup(stop)
	b.c = storev1alpha1connect.NewItemServiceClient(hc, "http://store")
	return b
}

func (b *bench) pass(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clock = b.clock.Add(d)
}

func (b *bench) put(t *testing.T, key string, log bool, expires time.Duration) uint64 {
	t.Helper()
	p := &storev1alpha1.Put{Key: []byte(key), Value: []byte("v"), Log: log}
	if expires > 0 {
		p.ExpiresAt = timestamppb.New(b.clock.Add(expires))
	}
	res, err := b.c.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{p}}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetItems()[0].GetVersion()
}

func (b *bench) position(t *testing.T) (head, epoch uint64) {
	t.Helper()
	res, err := b.c.Query(context.Background(), connect.NewRequest(&storev1alpha1.QueryRequest{Prefix: []byte("none/")}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetLogHead(), res.Msg.GetLogEpoch()
}

// tail opens a tail and gives what it receives next.
func (b *bench) tail(t *testing.T, from, epoch uint64) func() (*storev1alpha1.TailLogResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	stream, err := b.c.TailLog(ctx, connect.NewRequest(&storev1alpha1.TailLogRequest{FromSequence: from, LogEpoch: epoch}))
	if err != nil {
		t.Fatal(err)
	}
	return func() (*storev1alpha1.TailLogResponse, error) {
		if stream.Receive() {
			return stream.Msg(), nil
		}
		return nil, stream.Err()
	}
}

func wantReason(t *testing.T, err error, want string) {
	t.Helper()
	if got, _ := refusal.Reason(err); got != want {
		t.Fatalf("%v, want the reason %s", err, want)
	}
}

func TestScopedKit(t *testing.T) {
	scopedtest.Run(t, func(t *testing.T) storev1alpha1connect.ItemServiceClient {
		s, err := New(Options{AllowRestore: true})
		if err != nil {
			t.Fatal(err)
		}
		hc, stop := socket.InProcess(s.Handler())
		t.Cleanup(stop)
		return storev1alpha1connect.NewItemServiceClient(hc, "http://store")
	})
}

func TestTheVersionContinuesOverAnExpiredItemUntilASweepFreesIt(t *testing.T) {
	b := start(t, Options{})
	b.put(t, "a", false, time.Second)
	b.pass(2 * time.Second)
	if v := b.put(t, "a", false, time.Second); v != 2 {
		t.Fatalf("version %d over an expired item, want 2", v)
	}
	b.pass(2 * time.Second)
	b.Sweep()
	if v := b.put(t, "a", false, 0); v != 1 {
		t.Fatalf("version %d after the sweep, want 1", v)
	}
	if n := len(b.state.keys); n != 1 || len(b.state.items) != 1 {
		t.Fatalf("%d keys and %d items, want 1 and 1", n, len(b.state.items))
	}
}

func TestATailSeesAnExpiryWithoutTheSweeper(t *testing.T) {
	b := start(t, Options{})
	head, epoch := b.position(t)
	next := b.tail(t, head, epoch)
	b.put(t, "a", true, time.Second)
	if r, err := next(); err != nil || r.GetDeleted() || string(r.GetKey()) != "a" {
		t.Fatalf("%v, %v", r, err)
	}
	b.pass(2 * time.Second)
	if r, err := next(); err != nil || !r.GetDeleted() || r.GetSequence() != head+2 {
		t.Fatalf("%v, %v", r, err)
	}
}

func TestATrimEndsATailThatFellBehindAndKeepsTheSequence(t *testing.T) {
	b := start(t, Options{Retention: time.Minute})
	_, epoch := b.position(t)
	b.put(t, "a", true, 0)
	b.pass(2 * time.Minute)
	b.put(t, "b", true, 0)
	b.Sweep()
	_, err := b.tail(t, 1, epoch)()
	wantReason(t, err, "sequence_expired")
	// The floor itself is a good position: the rows after it are all there.
	if r, err := b.tail(t, 2, epoch)(); err != nil || r.GetSequence() != 3 {
		t.Fatalf("%v, %v", r, err)
	}
	b.pass(2 * time.Minute)
	b.Sweep()
	if head, _ := b.position(t); head != 3 {
		t.Fatalf("the head is %d after a trim of every row, want 3", head)
	}
}

func TestResetEndsAnOpenTailAndRefusesAnOldPosition(t *testing.T) {
	b := start(t, Options{})
	head, epoch := b.position(t)
	next := b.tail(t, head, epoch)
	b.Reset()
	_, err := next()
	wantReason(t, err, "sequence_expired")
	_, err = b.tail(t, head, epoch)()
	wantReason(t, err, "sequence_expired")
}

func TestATailOfMoreThanOneBatchHasNoGap(t *testing.T) {
	b := start(t, Options{})
	head, epoch := b.position(t)
	const n = 2*tailBatch + 7
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := w; i < n; i += 8 {
				b.put(t, fmt.Sprintf("k/%04d", i), true, 0)
			}
		})
	}
	next := b.tail(t, head, epoch)
	for i := range uint64(n) {
		if r, err := next(); err != nil || r.GetSequence() != head+1+i {
			t.Fatalf("row %d: %v, %v", i, r, err)
		}
	}
	wg.Wait()
}

// What a read gives out shares no memory with the store. Only a host that calls the handler as a Go value could see it.
func TestAnAnswerSharesNoMemoryWithTheStore(t *testing.T) {
	b := start(t, Options{})
	b.put(t, "a", false, 0)
	get := func() *storev1alpha1.DriverItem {
		res, err := b.Get(context.Background(), connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte("a")}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetItem()
	}
	get().Value[0] = 'x'
	if v := string(get().GetValue()); v != "v" {
		t.Fatalf("the value is %q", v)
	}
}

// A host's test sets the time in Options, and an item ends by it: the real clock never passes the expiry of an hour here.
func TestAnItemEndsByTheClockOfTheOptions(t *testing.T) {
	var mu sync.Mutex
	at := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	s, err := New(Options{Clock: func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at
	}})
	if err != nil {
		t.Fatal(err)
	}
	pass := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(d)
	}
	ctx := context.Background()
	if _, err := s.Transact(ctx, connect.NewRequest(&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{
		{Key: []byte("a"), Value: []byte("v"), ExpiresAt: timestamppb.New(at.Add(time.Hour))},
	}})); err != nil {
		t.Fatal(err)
	}
	get := func() error {
		_, err := s.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte("a")}))
		return err
	}
	pass(time.Hour - time.Millisecond)
	if err := get(); err != nil {
		t.Fatalf("before its expiry: %v", err)
	}
	pass(time.Millisecond)
	if err := get(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("at its expiry: %v, want not_found", err)
	}
}

func TestOptions(t *testing.T) {
	for _, o := range []Options{{Retention: MaxRetention + 1}, {Retention: -1}, {SweepInterval: -1}} {
		if _, err := New(o); err == nil {
			t.Errorf("%+v was taken", o)
		}
	}
}

func TestTheEntryBindsTheDriverByName(t *testing.T) {
	reg := driver.NewRegistry[storev1alpha1connect.ItemServiceClient]()
	if err := reg.Add(Entry()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, closeFn, err := reg.Open(ctx, EntryName, driver.Settings{"sweepInterval": "1m", "allowRestore": true}, driver.Require{Binding: "sessions", Durability: driver.DurabilityLossy, TailLog: true, Counter: true})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if _, err := c.Add(ctx, connect.NewRequest(&storev1alpha1.AddRequest{Key: []byte("n"), Delta: 1, Ceiling: 1})); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.Open(ctx, EntryName, nil, driver.Require{Binding: "durable", Durability: driver.DurabilityStrict}); err == nil {
		t.Error("a host that needs a strict store got this one")
	}
	for name, s := range map[string]driver.Settings{
		"an unknown key": {"table": "t"}, "a bad duration": {"retention": "soon"}, "a long retention": {"retention": "9999h"},
	} {
		if _, _, err := reg.Open(ctx, EntryName, s, driver.Require{}); !errors.Is(err, driver.ErrSettings) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
