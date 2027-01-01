package seal_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"fmt"
	"strings"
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

// More of the block beside an import (importing.go): calls that another call or another instance overtakes.

func trySeal(e *env, scope string) ([]byte, error) {
	res, err := e.client.Seal(context.Background(), connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: scope, Address: []string{"a"}, Plaintext: []byte("p")}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetEnvelope(), nil
}

func emptyStore(items *fakeItems) {
	for _, k := range items.keysWith("") {
		items.remove(k)
	}
}

// movableClock is a block's clock that a test moves on.
type movableClock struct{ passed atomic.Int64 }

func (c *movableClock) now() time.Time {
	return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(c.passed.Load()))
}

func (c *movableClock) add(d time.Duration) { c.passed.Add(int64(d)) }

// A Rewrap pass over several keys that meets the marker at its first write holds no data key afterwards.
func TestImportARewrapThatMeetsTheMarkerKeepsNoKey(t *testing.T) {
	var own *env
	with := false
	other, err := ecdh.P384().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{7}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	e := start(t, setup{wraps: seal.WrapsProven, recipients: func(context.Context) ([]*ecdh.PublicKey, error) {
		list := []*ecdh.PublicKey{own.block.WrappingKey()}
		if with {
			list = append(list, other.PublicKey())
		}
		return list, nil
	}})
	own = e
	for i := range 8 {
		if _, err := e.mac(conformance.PurposeEpoch, fmt.Sprintf("t-%d", i), epoch); err != nil {
			t.Fatal(err)
		}
	}
	with = true
	e.items.set(importMarker)
	_, err = e.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
	wantImporting(t, "rewrap", err)
	if n := e.block.CachedKeys(); n != 0 {
		t.Errorf("the block holds %d data keys after its write met the marker, want 0", n)
	}
}

// A Mac is under way when another call meets the marker. It writes nothing, reads the store again, beside the marker, and its key is
// cached in a block that is not settled. The store is then emptied, and the block is called again while it is still empty, or after
// another instance has made its keys there. The hash is one of the key that the store holds.
func TestImportACallUnderWayKeepsNoKeyTheStoreDoesNotHold(t *testing.T) {
	for _, c := range []struct {
		purpose    string
		generation uint32
	}{{conformance.PurposeEpoch, epoch}, {conformance.PurposeMac, 0}} {
		for _, underRoot := range []bool{false, true} {
			for _, filled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/root=%v/filled=%v", c.purpose, underRoot, filled), func(t *testing.T) {
					clock := &movableClock{}
					e := start(t, setup{wraps: seal.WrapsProven, underRoot: underRoot, now: clock.now, limit: 1 << 20, reserve: 1024})
					if _, err := e.mac(c.purpose, "t-1", c.generation); err != nil {
						t.Fatal(err)
					}
					e.seal(t, "t-9", "p") // a generation for the mark below, whose write meets the marker
					clock.add(2 * time.Hour)
					var once atomic.Bool
					entered, goOn := make(chan struct{}), make(chan struct{})
					hook := func(key string) {
						if key != importMarker && once.CompareAndSwap(false, true) {
							close(entered)
							<-goOn
						}
					}
					e.items.beforeGet.Store(&hook)
					done := make(chan error, 1)
					go func() { _, err := e.mac(c.purpose, "t-1", c.generation); done <- err }()
					<-entered
					e.items.set(importMarker)
					_, err := e.client.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t-9", Generation: 1}))
					wantImporting(t, "mark", err)
					close(goOn)
					t.Logf("the call under way answered %v", <-done) // the test is of what the block keeps, either answer will do
					e.items.beforeGet.Store(nil)
					emptyStore(e.items)
					other := start(t, setup{wraps: seal.WrapsProven, underRoot: underRoot, items: e.items, keys: e.keys})
					var want []byte
					if filled {
						if want, err = other.mac(c.purpose, "t-1", c.generation); err != nil {
							t.Fatal(err)
						}
					}
					got, err := e.mac(c.purpose, "t-1", c.generation)
					if err != nil {
						t.Fatal(err)
					}
					if !filled {
						if want, err = other.mac(c.purpose, "t-1", c.generation); err != nil {
							t.Fatal(err)
						}
					}
					if !bytes.Equal(got, want) {
						t.Error("the hash is of a key that the store does not hold")
					}
				})
			}
		}
	}
}

// A settled block looks for the marker only when it writes: after its cache has ended it reads the store again and goes on.
func TestImportASettledBlockServesAfterItsCacheEnds(t *testing.T) {
	clock := &movableClock{}
	e := start(t, setup{wraps: seal.WrapsProven, now: clock.now, limit: 1 << 20, reserve: 1024})
	envl := e.seal(t, "t-1", "p")
	if _, err := e.mac(conformance.PurposeMac, "t-1", 0); err != nil {
		t.Fatal(err)
	}
	e.items.set(importMarker)
	for range 3 {
		clock.add(2 * time.Hour)
		if _, err := trySeal(e, "t-1"); err != nil {
			t.Errorf("seal: %v", err)
		}
		if _, err := e.open("t-1", envl); err != nil {
			t.Errorf("open: %v", err)
		}
		if _, err := e.mac(conformance.PurposeMac, "t-1", 0); err != nil {
			t.Errorf("mac: %v", err)
		}
	}
}

// A write that meets the marker drops what the block had reserved of seals: they are counted in the store as it was. Here the store is
// emptied and another instance makes the same number there: the block reserves in that counter before it seals.
func TestImportAWriteThatMeetsTheMarkerDropsTheReservation(t *testing.T) {
	e := start(t, setup{wraps: seal.WrapsProven, limit: 1 << 20, reserve: 1024})
	e.seal(t, "t-1", "p")
	e.items.set(importMarker)
	_, err := e.client.MarkCompromised(context.Background(), connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Generation: 1}))
	wantImporting(t, "mark", err)
	emptyStore(e.items)
	other := start(t, setup{wraps: seal.WrapsProven, limit: 1 << 20, reserve: 1024, items: e.items, keys: e.keys})
	other.seal(t, "t-1", "p")
	before := values(e.items)
	e.seal(t, "t-1", "p")
	if values(e.items) == before {
		t.Errorf("no seal was reserved in the store as it is now:\n%s", before)
	}
}

// Two instances that do not list one another, started on one empty store: the one that makes its key second takes another number.
func TestImportTwoBlocksOnAnEmptyStoreMakeNoSecondKeyOfANumber(t *testing.T) {
	items := newFakeItems()
	a := start(t, setup{wraps: seal.WrapsProven, items: items})
	b := start(t, setup{wraps: seal.WrapsProven, items: items})
	ran := false
	// Before a reads the marks of the line, which it does after it has found the store empty.
	hook := func(prefix string) {
		if !ran && strings.HasPrefix(prefix, "seal/mark2/") {
			ran = true
			b.seal(t, "t-1", "p")
		}
	}
	items.beforeQuery.Store(&hook)
	envl := a.seal(t, "t-1", "p")
	items.beforeQuery.Store(nil)
	if !ran {
		t.Fatal("the other block did not run")
	}
	// Each instance wraps for itself alone, so two wraps at one number are two data keys.
	if n := len(items.keysWith("seal/wrap2/t-1/kit-seal/1/")); n != 1 {
		t.Errorf("number 1 holds %d wraps, each of a data key of its own: %v", n, items.keysWith("seal/wrap2/"))
	}
	a.block.Forget()
	if _, err := a.open("t-1", envl); err != nil {
		t.Errorf("open: %v", err)
	}
}

// An import that runs after the block found the store empty, and before it looks at the number of its first make: the block makes no
// key at a number of the file, and while the import is not finished it is refused and keeps no key of it.
func TestImportBeforeTheLookAtTheNumberOfAFirstMake(t *testing.T) {
	const number = "seal/wrap2/t-2/kit-seal/1/"
	x := exported(t)
	alone := newFakeItems()
	x.importInto(t, itemsClient(t, alone))
	imported := len(alone.keysWith(number))
	if imported == 0 {
		t.Fatal("the file has no wrap at the number")
	}
	// How many calls an import needs to have written the wraps of the number.
	left := 0
	for ; ; left++ {
		probe := newFakeItems()
		if err := x.tryImport(&stopping{ItemServiceClient: itemsClient(t, probe), left: left}); err == nil {
			t.Fatal("no stop with the wraps written")
		}
		if len(probe.keysWith(number)) > 0 {
			break
		}
	}
	for name, whole := range map[string]bool{"a whole import": true, "a stopped import": false} {
		t.Run(name, func(t *testing.T) {
			target := newFakeItems()
			client := itemsClient(t, target)
			e := start(t, setup{wraps: seal.WrapsProven, items: target}) // another wrapping key than the source's
			ran := false
			hook := func(prefix string) {
				if ran || prefix != number {
					return
				}
				ran = true
				if whole {
					x.importInto(t, client)
				} else {
					_ = x.tryImport(&stopping{ItemServiceClient: client, left: left})
				}
			}
			target.beforeQuery.Store(&hook)
			_, err := trySeal(e, "t-2")
			target.beforeQuery.Store(nil)
			if !ran {
				t.Fatal("the block did not look at the number")
			}
			if !whole {
				wantImporting(t, "seal", err)
				if n := e.block.CachedKeys(); n != 0 {
					t.Errorf("the block holds %d data keys, want 0", n)
				}
			}
			if got := len(target.keysWith(number)); got != imported {
				t.Errorf("number 1 holds %d wraps, the import wrote %d (the seal: %v)", got, imported, err)
			}
		})
	}
}

// An Abort, and another import that has written the same line again, between the block's read of the marker and its second read of the
// item: the block reads the marker once more, is refused and does not settle.
func TestImportAbortAndAnotherImportBetweenTheGatesReads(t *testing.T) {
	x := exported(t)
	wraps := func(f *fakeItems) bool { return linesToo(f) && len(f.keysWith("seal/wrap2/")) > 0 }
	items := x.stoppedImport(t, wraps)
	client := itemsClient(t, items)
	// How many calls an import needs to have written wraps.
	left := 0
	for ; ; left++ {
		probe := newFakeItems()
		if err := x.tryImport(&stopping{ItemServiceClient: itemsClient(t, probe), left: left}); err == nil {
			t.Fatal("no stop with wraps written")
		}
		if wraps(probe) {
			break
		}
	}
	e := x.block(t, items)
	state := 0
	before := func(key string) {
		if key == importMarker && state == 0 {
			state = 1
			x.abort(t, items) // the block then reads no marker
			state = 2
		}
	}
	after := func(key string) {
		if key == importMarker && state == 2 {
			state = 3
			_ = x.tryImport(&stopping{ItemServiceClient: client, left: left})
		}
	}
	items.beforeGet.Store(&before)
	items.afterGet.Store(&after)
	_, err := e.open("t-1", x.sealed["t-1"])
	items.beforeGet.Store(nil)
	items.afterGet.Store(nil)
	if state != 3 || !wraps(items) {
		t.Fatalf("state %d, %v", state, items.keysWith(""))
	}
	wantImporting(t, "the open that both ran within", err)
	_, err = e.open("t-1", x.sealed["t-1"])
	wantImporting(t, "the next open", err)
}

// Calls of every kind on two instances while the marker comes and goes: none hangs, and with no marker at the end every value opens.
func TestImportMarkerComesAndGoes(t *testing.T) {
	for name, underRoot := range map[string]bool{"wrapped": false, "under the root": true} {
		t.Run(name, func(t *testing.T) {
			s := setup{underRoot: underRoot, limit: 1 << 20, reserve: 3}
			a := start(t, s)
			s.items, s.keys = a.items, a.keys
			b := start(t, s)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var mu sync.Mutex
			sealed := map[string][][]byte{}
			var wg sync.WaitGroup
			stop := make(chan struct{})
			for i := range 12 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					e := a
					if i%2 == 1 {
						e = b
					}
					for n := 0; ; n++ {
						select {
						case <-stop:
							return
						case <-ctx.Done():
							t.Error("did not end")
							return
						default:
						}
						scope := fmt.Sprintf("t-%d", n%4)
						switch {
						case n%23 == 22:
							_, _ = e.client.Rewrap(ctx, connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
						case n%31 == 30:
							_, _ = e.rotate(scope)
						case n%37 == 36:
							_, _ = e.client.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "gone"}))
						case n%41 == 40:
							e.block.Forget()
						case n%5 == 4:
							_, _ = e.mac(conformance.PurposeEpoch, "gone", epoch)
						default:
							if envl, err := trySeal(e, scope); err == nil {
								mu.Lock()
								if len(sealed[scope]) < 100 {
									sealed[scope] = append(sealed[scope], envl)
								}
								mu.Unlock()
							}
						}
					}
				}()
			}
			for range 50 {
				a.items.set(importMarker)
				time.Sleep(time.Millisecond)
				a.items.remove(importMarker)
				time.Sleep(4 * time.Millisecond)
			}
			close(stop)
			wg.Wait()
			a.block.Forget()
			b.block.Forget()
			for scope, list := range sealed {
				for _, envl := range list {
					if _, err := b.open(scope, envl); err != nil {
						t.Fatalf("a sealed value does not open: %v", err)
					}
				}
			}
		})
	}
}

// A first make on an empty store looks at its number once more, just before it writes. The calls of a first seal there: two to find the
// store empty, the marks, that look, the write with the condition, and the reservation of seals of a block that has settled.
func TestImportStoreCallsOfAFirstMakeOnAnEmptyStore(t *testing.T) {
	for name, c := range map[string]struct {
		underRoot bool
		want      []string
	}{
		"wraps": {want: []string{
			"query seal/", "get seal/import",
			"query seal/mark2/t-1/kit-seal/", "get seal/mark2/t-1/kit-seal/1",
			"query seal/wrap2/t-1/kit-seal/1/", "transact",
			"get seal/count2/t-1/kit-seal/1", "get seal/import", "transact",
		}},
		"under the root": {underRoot: true, want: []string{
			"query seal/", "get seal/import",
			"query seal/rootmark/t-1/kit-seal/", "get seal/rootmark/t-1/kit-seal/1",
			"transact",
			"get seal/rootcount/t-1/kit-seal/1", "get seal/import", "transact",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := start(t, setup{wraps: seal.WrapsProven, underRoot: c.underRoot})
			var calls []string
			get := func(key string) { calls = append(calls, "get "+key) }
			query := func(prefix string) { calls = append(calls, "query "+prefix) }
			transact := func(*storev1alpha1.TransactRequest) { calls = append(calls, "transact") }
			e.items.beforeGet.Store(&get)
			e.items.beforeQuery.Store(&query)
			e.items.beforeTransact.Store(&transact)
			e.seal(t, "t-1", "p")
			if got, want := strings.Join(calls, "\n"), strings.Join(c.want, "\n"); got != want {
				t.Errorf("store calls:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
