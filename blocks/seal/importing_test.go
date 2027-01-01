package seal_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/wrapsfile"
	"atoom.id/common/call"
	"atoom.id/socket"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

const importMarker = "seal/import"

// The block beside an import of a file of wraps (importing.go): the file is exported from one store and imported into another one that
// blocks with the same keys use.

type imported struct {
	source *env
	file   *wrapsfile.File
	sealed map[string][]byte // an envelope of each data key of the source, by a name: "t-1 old", "t-1", "t-2"
	want   string            // the items of a store after one whole import
}

func itemsClient(t *testing.T, items *fakeItems) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	hc, stop := socket.InProcess(storev1alpha1connect.NewItemServiceHandler(items))
	t.Cleanup(stop)
	return storev1alpha1connect.NewItemServiceClient(hc, "http://store", call.ClientOptions()...)
}

func exported(t *testing.T) *imported {
	t.Helper()
	src := start(t, setup{wraps: seal.WrapsProven})
	x := &imported{source: src, sealed: map[string][]byte{}}
	x.sealed["t-1 old"] = src.seal(t, "t-1", "one")
	if _, err := src.rotate("t-1"); err != nil {
		t.Fatal(err)
	}
	x.sealed["t-1"] = src.seal(t, "t-1", "two")
	x.sealed["t-2"] = src.seal(t, "t-2", "three")
	var pub []*ecdh.PublicKey
	for _, k := range src.keys.agree {
		pub = append(pub, k.PublicKey())
	}
	var file bytes.Buffer
	if _, err := wrapsfile.Export(context.Background(), itemsClient(t, src.items), &file, wrapsfile.ExportOptions{
		Installation: "test", Keys: pub, Require: pub, NoChanges: true, TempDir: t.TempDir(),
	}); err != nil {
		t.Fatal(err)
	}
	f, err := wrapsfile.Read(bytes.NewReader(file.Bytes()), wrapsfile.Expect{Installation: "test", Recipients: pub})
	if err != nil {
		t.Fatal(err)
	}
	x.file = f
	whole := newFakeItems()
	x.importInto(t, itemsClient(t, whole))
	x.want = values(whole)
	return x
}

func (x *imported) tryImport(items storev1alpha1connect.ItemServiceClient) error {
	_, err := wrapsfile.Import(context.Background(), items, x.file, wrapsfile.ImportOptions{InstancesStopped: true})
	return err
}

func (x *imported) importInto(t *testing.T, items storev1alpha1connect.ItemServiceClient) {
	t.Helper()
	if err := x.tryImport(items); err != nil {
		t.Fatal(err)
	}
}

// block starts a block over a store with the source's keys.
func (x *imported) block(t *testing.T, items *fakeItems) *env {
	t.Helper()
	return start(t, setup{wraps: seal.WrapsProven, items: items, keys: x.source.keys})
}

func (x *imported) opensAll(t *testing.T, e *env) {
	t.Helper()
	for name, envl := range x.sealed {
		scope, _, _ := strings.Cut(name, " ")
		if _, err := e.open(scope, envl); err != nil {
			t.Errorf("open %s: %v", name, err)
		}
	}
}

// stopping is a store client that fails every call after the first left ones.
type stopping struct {
	storev1alpha1connect.ItemServiceClient
	left int
}

var errStopped = connect.NewError(connect.CodeUnavailable, errors.New("stopped"))

func (s *stopping) pass() bool {
	s.left--
	return s.left >= 0
}

func (s *stopping) Get(ctx context.Context, req *connect.Request[storev1alpha1.ItemGetRequest]) (*connect.Response[storev1alpha1.ItemGetResponse], error) {
	if !s.pass() {
		return nil, errStopped
	}
	return s.ItemServiceClient.Get(ctx, req)
}

func (s *stopping) Query(ctx context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	if !s.pass() {
		return nil, errStopped
	}
	return s.ItemServiceClient.Query(ctx, req)
}

func (s *stopping) Transact(ctx context.Context, req *connect.Request[storev1alpha1.TransactRequest]) (*connect.Response[storev1alpha1.TransactResponse], error) {
	if !s.pass() {
		return nil, errStopped
	}
	return s.ItemServiceClient.Transact(ctx, req)
}

// keyCalls makes each call that reads or changes a data key or a mark, and returns its answer.
func keyCalls(e *env, scope string, envl []byte) map[string]error {
	ctx := context.Background()
	out := map[string]error{}
	_, out["seal"] = e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: scope, Address: []string{"a"}, Plaintext: []byte("p")}))
	_, out["open"] = e.open(scope, envl)
	_, out["mac"] = e.mac(conformance.PurposeMac, scope, 0)
	_, out["rotate"] = e.rotate(scope)
	_, out["erase"] = e.client.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: scope}))
	_, out["mark"] = e.client.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: scope, Generation: 1}))
	_, out["rewrap"] = e.client.Rewrap(ctx, connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
	return out
}

func wantImporting(t *testing.T, call string, err error) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeUnavailable || reasonOf(err) != seal.ReasonImporting {
		t.Errorf("%s: %v, want unavailable/%s", call, err, seal.ReasonImporting)
	}
}

// refusesAll holds that every key call of the block is refused as importing and that none of them writes.
func refusesAll(t *testing.T, e *env, envl []byte) {
	t.Helper()
	before, writes := values(e.items), e.items.transacts.Load()
	for call, err := range keyCalls(e, "t-1", envl) {
		wantImporting(t, call, err)
	}
	if after := values(e.items); after != before {
		t.Errorf("the store changed:\n%s\nwas:\n%s", after, before)
	}
	if n := e.items.transacts.Load() - writes; n != 0 {
		t.Errorf("%d transactions while the marker is there", n)
	}
}

func TestImportStoppedAfterEveryCall(t *testing.T) {
	x := exported(t)
	stops := 0
	for n := 0; ; n++ {
		target := newFakeItems()
		client := itemsClient(t, target)
		err := x.tryImport(&stopping{ItemServiceClient: client, left: n})
		if err == nil {
			break
		}
		m, err := wrapsfile.State(context.Background(), client, wrapsfile.StateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if m == nil {
			if got := values(target); got != "" {
				t.Fatalf("stopped after %d calls: items and no marker:\n%s", n, got)
			}
			continue
		}
		stops++
		e := x.block(t, target)
		refusesAll(t, e, x.sealed["t-1"])
		// Going on ends as one run does, and the block that was refused serves.
		x.importInto(t, client)
		if got := values(target); got != x.want {
			t.Fatalf("stopped after %d calls, then ended:\n%s\nwant:\n%s", n, got, x.want)
		}
		x.opensAll(t, e)

		// The same stop, taken back.
		target = newFakeItems()
		client = itemsClient(t, target)
		if err := x.tryImport(&stopping{ItemServiceClient: client, left: n}); err == nil {
			t.Fatalf("stopped after %d calls: the second run ended", n)
		}
		e = x.block(t, target)
		_, err = e.open("t-1", x.sealed["t-1"])
		wantImporting(t, "open", err)
		if _, err := wrapsfile.Abort(context.Background(), client, x.file, wrapsfile.AbortOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := values(target); got != "" {
			t.Fatalf("stopped after %d calls, then aborted:\n%s", n, got)
		}
		if _, err := e.open("t-1", e.seal(t, "t-1", "after")); err != nil {
			t.Errorf("stopped after %d calls, then aborted: %v", n, err)
		}
	}
	if stops < 5 {
		t.Fatalf("only %d stops with the marker there", stops)
	}
}

func TestImportStoppedOnAFullStore(t *testing.T) {
	x := exported(t)
	for n := 0; ; n++ {
		target := newFakeItems()
		target.set("seal/count2/x")
		client := itemsClient(t, target)
		err := x.tryImport(&stopping{ItemServiceClient: client, left: n})
		m, serr := wrapsfile.State(context.Background(), client, wrapsfile.StateOptions{})
		if serr != nil {
			t.Fatal(serr)
		}
		var r *wrapsfile.Refusal
		if errors.As(err, &r) && r.Reason == wrapsfile.ReasonNotEmpty {
			if m != nil {
				t.Fatal("not_empty left the marker")
			}
			return
		}
		if err == nil || n > 10 {
			t.Fatalf("an import into a full store: %v", err)
		}
		if m == nil {
			continue
		}
		e := x.block(t, target)
		refusesAll(t, e, x.sealed["t-1"])
		if _, err := wrapsfile.Abort(context.Background(), client, x.file, wrapsfile.AbortOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(target.keysWith(""), " "); got != "seal/count2/x" {
			t.Fatalf("after Abort: %s", got)
		}
		e.seal(t, "t-1", "after")
	}
}

// A store that is away at the first calls answers as before, and nothing is remembered: the marker is read at the next call.
func TestImportStoreAwayAtTheStart(t *testing.T) {
	items := newFakeItems()
	items.fail.Store(true)
	e := start(t, setup{items: items})
	req := connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Address: []string{"a"}, Plaintext: []byte("p")})
	if _, err := e.client.Seal(context.Background(), req); reasonOf(err) != seal.ReasonStore {
		t.Fatalf("seal with the store away: %v", err)
	}
	items.set(importMarker)
	items.fail.Store(false)
	_, err := e.client.Seal(context.Background(), req)
	wantImporting(t, "seal", err)
	items.remove(importMarker)
	e.seal(t, "t-1", "p")
}

// A block that used the empty store, and failed there, remembers nothing: it finds the marker of an import that starts later.
func TestImportBeginsAfterTheBlockUsedTheEmptyStore(t *testing.T) {
	x := exported(t)
	target := newFakeItems()
	client := itemsClient(t, target)
	e := x.block(t, target)
	if _, err := e.open("t-1", x.sealed["t-1"]); reasonOf(err) != seal.ReasonOpen {
		t.Fatalf("open on an empty store: %v", err)
	}
	if res, err := e.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{})); err != nil || res.Msg.GetWritten() != 0 {
		t.Fatalf("rewrap of an empty store: %v %v", res, err)
	}
	for n := 1; ; n++ {
		if err := x.tryImport(&stopping{ItemServiceClient: client, left: n}); err == nil {
			t.Fatal("no stop with marks or wraps written")
		}
		if len(target.keysWith("seal/wrap2/")) > 0 {
			break
		}
		target = newFakeItems()
		client = itemsClient(t, target)
		e = x.block(t, target)
		_, _ = e.open("t-1", x.sealed["t-1"])
	}
	refusesAll(t, e, x.sealed["t-1"])
	x.importInto(t, client)
	x.opensAll(t, e)
	if got := generation(t, e.seal(t, "t-1", "p")); got != 2 {
		t.Errorf("sealed with generation %d, want the newest of the file", got)
	}
}

// The import starts, or runs whole, between the store calls of one call of the block.
func TestImportBetweenTheBlocksCalls(t *testing.T) {
	x := exported(t)
	// started is an import that stops with the marker written and the store found empty.
	started := func(client storev1alpha1connect.ItemServiceClient) error {
		_ = x.tryImport(&stopping{ItemServiceClient: client, left: 3})
		return nil
	}
	whole := x.tryImport
	for _, at := range []string{"before the gate looks for an item", "after the gate read the marker", "before the first write"} {
		for name, run := range map[string]func(storev1alpha1connect.ItemServiceClient) error{"started": started, "whole": whole} {
			t.Run(name+" "+at, func(t *testing.T) {
				target := newFakeItems()
				client := itemsClient(t, target)
				e := x.block(t, target)
				ran := false
				once := func() {
					if ran {
						return
					}
					ran = true
					target.beforeQuery.Store(nil)
					target.afterGet.Store(nil)
					target.beforeTransact.Store(nil)
					if err := run(client); err != nil {
						t.Error(err)
					}
				}
				query := func(string) { once() }
				get := func(key string) {
					if key == importMarker {
						once()
					}
				}
				transact := func(*storev1alpha1.TransactRequest) { once() }
				switch at {
				case "before the gate looks for an item":
					target.beforeQuery.Store(&query)
				case "after the gate read the marker":
					target.afterGet.Store(&get)
				default:
					target.beforeTransact.Store(&transact)
				}
				res, err := e.client.Seal(context.Background(), connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "t-2", Address: []string{"a"}, Plaintext: []byte("p")}))
				if !ran {
					t.Fatal("the import did not run")
				}
				if name == "started" {
					wantImporting(t, "seal", err)
					if got := target.keysWith(""); len(got) != len(target.keysWith(importMarker)) {
						t.Errorf("written beside the import's items: %v", got)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				// The call takes the imported key, not one of its own.
				if _, err := x.source.open("t-2", res.Msg.GetEnvelope()); err != nil {
					t.Errorf("the seal used another key: %v", err)
				}
				if got := values(target); !strings.HasPrefix(got, "seal/count2/") || !strings.HasSuffix(got, x.want) {
					t.Errorf("the store:\n%s\nwant the imported items and a counter:\n%s", got, x.want)
				}
			})
		}
	}
}

// A block that has found an item and no marker reads it again only before a write. A write that finds it there is refused, and the block
// looks at the store again at every call from then on.
func TestImportMarkerBesideARememberingBlock(t *testing.T) {
	for name, underRoot := range map[string]bool{"wrapped": false, "under the root": true} {
		t.Run(name, func(t *testing.T) {
			e := start(t, setup{underRoot: underRoot})
			e.seal(t, "t-1", "p")
			envl := e.seal(t, "t-2", "p") // the block finds an item now
			e.items.set(importMarker)
			// A settled block opens what it holds until one of its writes meets the marker.
			if _, err := e.open("t-2", envl); err != nil {
				t.Errorf("open with a cached key: %v", err)
			}
			before := values(e.items)
			writes := e.items.transacts.Load()
			ctx := context.Background()
			_, err := e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "new", Address: []string{"a"}, Plaintext: []byte("p")}))
			wantImporting(t, "seal of a new scope", err)
			if n := e.items.transacts.Load() - writes; n != 0 {
				t.Errorf("the first make sent %d transactions", n)
			}
			_, err = e.open("t-2", envl)
			wantImporting(t, "open with a cached key, after a write met the marker", err)
			for call, err := range keyCalls(e, "t-1", envl) {
				if underRoot && call == "rewrap" {
					continue // refused as under_root whatever the store holds
				}
				wantImporting(t, call, err)
			}
			if after := values(e.items); after != before {
				t.Errorf("the store changed:\n%s\nwas:\n%s", after, before)
			}
			e.items.remove(importMarker)
			if _, err := e.open("t-2", envl); err != nil {
				t.Errorf("open after the marker: %v", err)
			}
		})
	}
}

// A Rewrap that writes a wrap for a new recipient, and one that removes a wrap, change nothing beside a marker.
func TestImportMarkerBesideARewrap(t *testing.T) {
	other, err := ecdh.P384().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{7}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	for name, removing := range map[string]bool{"writes": false, "removes": true} {
		t.Run(name, func(t *testing.T) {
			var list []*ecdh.PublicKey
			var own *ecdh.PublicKey
			recipients := func(context.Context) ([]*ecdh.PublicKey, error) { return list, nil }
			keys := newFakeKeys(seal.KeyPurposes("", conformance.Purposes()))
			items := newFakeItems()
			probe := start(t, setup{wraps: seal.WrapsProven, keys: keys, items: newFakeItems()})
			probe.seal(t, "t-1", "p")
			for _, k := range keys.agree {
				own = k.PublicKey()
			}
			list = []*ecdh.PublicKey{own}
			if removing {
				list = append(list, other.PublicKey())
			}
			e := start(t, setup{wraps: seal.WrapsProven, keys: keys, items: items, recipients: recipients})
			e.seal(t, "t-1", "p")
			e.seal(t, "t-2", "p")
			if removing {
				list = []*ecdh.PublicKey{own}
			} else {
				list = []*ecdh.PublicKey{own, other.PublicKey()}
			}
			items.set(importMarker)
			before := values(items)
			_, err := e.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{RemoveUnlisted: removing}))
			wantImporting(t, "rewrap", err)
			if after := values(items); after != before {
				t.Errorf("the store changed:\n%s\nwas:\n%s", after, before)
			}
			items.remove(importMarker)
			res := rewrap(t, e, removing)
			if res.GetWritten() == 0 && res.GetRemoved() == 0 {
				t.Errorf("after the marker: %v", res)
			}
		})
	}
}

// writesTo says whether a transaction puts, or with deletes removes, an item whose key holds part.
func writesTo(req *storev1alpha1.TransactRequest, deletes bool, part string) bool {
	if deletes {
		for _, d := range req.GetDeletes() {
			if strings.Contains(string(d.GetKey()), part) {
				return true
			}
		}
		return false
	}
	for _, p := range req.GetPuts() {
		if strings.Contains(string(p.GetKey()), part) {
			return true
		}
	}
	return false
}

// heldBack makes a call of a block, and puts the marker just before the transaction that match names: that transaction holds the
// condition, changes nothing, and the call is importing.
func heldBack(t *testing.T, e *env, match func(*storev1alpha1.TransactRequest) bool, call func() error) {
	t.Helper()
	var before string
	var met, held bool
	hook := func(req *storev1alpha1.TransactRequest) {
		if met || !match(req) {
			return
		}
		met = true
		for _, c := range req.GetConditions() {
			held = held || (string(c.GetKey()) == importMarker && c.GetAbsent())
		}
		before = values(e.items)
		e.items.set(importMarker)
	}
	e.items.beforeTransact.Store(&hook)
	err := call()
	e.items.beforeTransact.Store(nil)
	if !met {
		t.Fatalf("the write did not run: %v", err)
	}
	if !held {
		t.Error("the write holds no condition on the marker")
	}
	wantImporting(t, "the call", err)
	e.items.remove(importMarker)
	if after := values(e.items); after != before {
		t.Errorf("the store changed:\n%s\nwas:\n%s", after, before)
	}
}

// A write of a block that has not settled holds the condition: the first write on an empty store.
func TestImportAWriteOfAnUnsettledBlockHoldsTheCondition(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		s   setup
		put string
	}{
		"the first make of a key":           {setup{wraps: seal.WrapsProven}, "/wrap2/new/"},
		"the first data key under the root": {setup{underRoot: true}, "/new/"},
	} {
		t.Run(name, func(t *testing.T) {
			e := start(t, c.s)
			heldBack(t, e, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, false, c.put) }, func() error {
				_, err := e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "new", Address: []string{"a"}, Plaintext: []byte("p")}))
				return err
			})
		})
	}
}

// looksFirst holds that a settled block, at a write that holds no condition, reads the marker just before the write that match names.
// build gives a settled block and the call that makes the write. The first run finds which write of the call it is, and that it holds no
// condition on the marker; the second puts the marker before the read that belongs to it, and the third has that read fail: in both the
// write is not made.
func looksFirst(t *testing.T, build func(t *testing.T) (*env, func() error), match func(*storev1alpha1.TransactRequest) bool) {
	t.Helper()
	e, call := build(t)
	n, at := 0, -1
	find := func(req *storev1alpha1.TransactRequest) {
		if at < 0 && match(req) {
			at = n
			for _, c := range req.GetConditions() {
				if string(c.GetKey()) == importMarker {
					t.Error("the write holds a condition on the marker")
				}
			}
		}
		n++
	}
	e.items.beforeTransact.Store(&find)
	if err := call(); err != nil {
		t.Fatal(err)
	}
	e.items.beforeTransact.Store(nil)
	if at < 0 {
		t.Fatal("the write did not run")
	}

	e, call = build(t)
	reads, writes := 0, e.items.transacts.Load()
	var before string
	marker := func(key string) {
		if key != importMarker {
			return
		}
		if reads == at {
			before = values(e.items)
			e.items.set(importMarker)
		}
		reads++
	}
	e.items.beforeGet.Store(&marker)
	err := call()
	e.items.beforeGet.Store(nil)
	wantImporting(t, "the call", err)
	if got := e.items.transacts.Load() - writes; got != int64(at) {
		t.Errorf("%d transactions, want the %d before the write", got, at)
	}
	e.items.remove(importMarker)
	if after := values(e.items); after != before {
		t.Errorf("the store changed:\n%s\nwas:\n%s", after, before)
	}
	// The marker took back that the block is settled: the next call asks the store for an item again.
	queries := e.items.queries.Load()
	if err := call(); err != nil {
		t.Errorf("after the marker: %v", err)
	}
	if e.items.queries.Load() == queries {
		t.Error("the block did not pass the gate again")
	}

	e, call = build(t)
	reads, writes = 0, e.items.transacts.Load()
	failing := func(key string) {
		if key == importMarker {
			if reads == at {
				e.items.fail.Store(true)
			}
			reads++
		}
	}
	e.items.beforeGet.Store(&failing)
	err = call()
	e.items.beforeGet.Store(nil)
	e.items.fail.Store(false)
	if connect.CodeOf(err) != connect.CodeUnavailable || reasonOf(err) != seal.ReasonStore {
		t.Errorf("with the marker not read: %v, want unavailable/%s", err, seal.ReasonStore)
	}
	if got := e.items.transacts.Load() - writes; got != int64(at) {
		t.Errorf("%d transactions, want the %d before the write", got, at)
	}
}

// writes are the blocks and calls of the tests of the places that write.
type writes struct {
	proven     func(t *testing.T) *env
	sealNew    func(e *env) error
	erase      func(e *env) error
	rewrapOnce func(e *env, remove bool) error
	listed     func(t *testing.T, first, then bool) *env
}

func writeFixtures(t *testing.T) writes {
	t.Helper()
	ctx := context.Background()
	other, err := ecdh.P384().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{7}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	proven := func(t *testing.T) *env {
		e := start(t, setup{wraps: seal.WrapsProven})
		e.seal(t, "t-1", "p")
		return e
	}
	sealNew := func(e *env) error {
		_, err := e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "new", Address: []string{"a"}, Plaintext: []byte("p")}))
		return err
	}
	erase := func(e *env) error {
		_, err := e.client.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t-1"}))
		return err
	}
	rewrapOnce := func(e *env, remove bool) error {
		_, err := e.client.Rewrap(ctx, connect.NewRequest(&sealv1alpha1.RewrapRequest{RemoveUnlisted: remove}))
		return err
	}
	// listed is a block whose list of recipients the test changes: first names the other key beside its own before the key is made.
	listed := func(t *testing.T, first, then bool) *env {
		var own *env
		with := first
		e := start(t, setup{wraps: seal.WrapsProven, recipients: func(context.Context) ([]*ecdh.PublicKey, error) {
			list := []*ecdh.PublicKey{own.block.WrappingKey()}
			if with {
				list = append(list, other.PublicKey())
			}
			return list, nil
		}})
		own = e
		e.seal(t, "t-1", "p")
		with = then
		return e
	}

	return writes{proven: proven, sealNew: sealNew, erase: erase, rewrapOnce: rewrapOnce, listed: listed}
}

// A write that deletes, writes over or adds to what is there holds the condition also in a settled block: one that lands while the
// marker is there changes nothing. One case for each such place.
func TestImportALateWriteOverWhatIsThereIsRefused(t *testing.T) {
	f := writeFixtures(t)
	proven, erase, rewrapOnce, listed := f.proven, f.erase, f.rewrapOnce, f.listed

	// createGuarded
	t.Run("the wraps that a Rewrap adds", func(t *testing.T) {
		e := listed(t, false, true)
		heldBack(t, e, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, false, "/wrap2/") }, func() error { return rewrapOnce(e, false) })
	})
	// deleteGuarded
	t.Run("the wraps that a Rewrap removes", func(t *testing.T) {
		e := listed(t, true, false)
		heldBack(t, e, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, true, "/wrap2/") }, func() error { return rewrapOnce(e, true) })
	})
	// deleteWraps
	t.Run("the wraps that an Erase removes", func(t *testing.T) {
		e := proven(t)
		heldBack(t, e, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, true, "/wrap2/") }, func() error { return erase(e) })
	})
	// deleteKeys
	t.Run("the counters that an Erase removes", func(t *testing.T) {
		e := proven(t)
		heldBack(t, e, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, true, "/count2/") }, func() error { return erase(e) })
	})
	// replaceUntrusted
	t.Run("an untrusted wrap that is written over", func(t *testing.T) {
		s := setup{wraps: seal.WrapsProven, purposes: epochPurposes(true)}
		first, _ := makeEpochKey(t, s)
		key := ownWrap(first, "t1", conformance.PurposeEpoch, "202701")
		overwrite(t, first.items, key, []byte("not an item"))
		s.keys, s.items = first.keys, first.items
		e := start(t, s)
		e.seal(t, "t-1", "p")
		heldBack(t, e, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, false, key) }, func() error {
			_, err := e.mac(conformance.PurposeEpoch, "t1", epoch)
			return err
		})
	})
}

// One case for each place of the block that writes with no condition once it is settled.
func TestImportAWriteOfASettledBlockLooksForTheMarker(t *testing.T) {
	ctx := context.Background()
	f := writeFixtures(t)
	proven, sealNew := f.proven, f.sealNew

	// createWraps
	t.Run("the first make of a key", func(t *testing.T) {
		looksFirst(t, func(t *testing.T) (*env, func() error) {
			e := proven(t)
			return e, func() error { return sealNew(e) }
		}, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, false, "/wrap2/new/") })
	})
	// reserve
	t.Run("the counter of seals", func(t *testing.T) {
		looksFirst(t, func(t *testing.T) (*env, func() error) {
			e := start(t, setup{wraps: seal.WrapsProven, limit: conformance.SealsPerGeneration, reserve: 1})
			e.seal(t, "t-1", "p")
			return e, func() error {
				_, err := e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Address: []string{"a"}, Plaintext: []byte("p")}))
				return err
			}
		}, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, false, "/count2/") })
	})
	// writeMark
	t.Run("a mark", func(t *testing.T) {
		looksFirst(t, func(t *testing.T) (*env, func() error) {
			e := proven(t)
			return e, func() error {
				_, err := e.client.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Generation: 1}))
				return err
			}
		}, func(r *storev1alpha1.TransactRequest) bool { return writesTo(r, false, "/mark2/") })
	})
	// makeRoot
	t.Run("a data key under the root", func(t *testing.T) {
		looksFirst(t, func(t *testing.T) (*env, func() error) {
			e := start(t, setup{underRoot: true})
			e.seal(t, "t-1", "p")
			return e, func() error { return sealNew(e) }
		}, func(r *storev1alpha1.TransactRequest) bool {
			return writesTo(r, false, "/new/") && !writesTo(r, false, "count")
		})
	})
}

// A write that meets the marker takes back that the block is settled, and what it holds of the store: when the marker is gone, a seal
// opens its key from the store again, and makes one where the store has none.
func TestImportAWriteThatMeetsTheMarkerDropsTheKeys(t *testing.T) {
	ctx := context.Background()
	for name, byCondition := range map[string]bool{"read before the write": false, "the condition of the write": true} {
		t.Run(name, func(t *testing.T) {
			e := start(t, setup{wraps: seal.WrapsProven})
			e.seal(t, "t-1", "p")
			e.seal(t, "t-2", "p")
			if byCondition {
				hook := func(*storev1alpha1.TransactRequest) { e.items.set(importMarker) }
				e.items.beforeTransact.Store(&hook)
				_, err := e.client.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t-2"}))
				e.items.beforeTransact.Store(nil)
				wantImporting(t, "erase", err)
			} else {
				e.items.set(importMarker)
				_, err := e.client.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t-2", Generation: 1}))
				wantImporting(t, "mark", err)
			}
			_, err := e.client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Address: []string{"a"}, Plaintext: []byte("p")}))
			wantImporting(t, "seal with a key that was cached", err)
			// The store is another one now: nothing of the old one is in it.
			for _, k := range e.items.keysWith("") {
				e.items.remove(k)
			}
			e.seal(t, "t-1", "p")
			if len(e.items.keysWith("seal/wrap2/t-1/")) == 0 {
				t.Error("sealed with a key that the store does not hold")
			}
		})
	}
}

// A write that was on its way when another call met the marker does not settle the block again when it succeeds.
func TestImportAWriteUnderWayDoesNotSettleAgain(t *testing.T) {
	ctx := context.Background()
	f := writeFixtures(t)
	e := f.listed(t, false, true)
	met := false
	hook := func(r *storev1alpha1.TransactRequest) {
		if met || !writesTo(r, false, "/wrap2/") {
			return
		}
		met = true
		e.items.set(importMarker)
		_, err := e.client.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Generation: 1}))
		wantImporting(t, "mark", err)
		e.items.remove(importMarker)
	}
	e.items.beforeTransact.Store(&hook)
	err := f.rewrapOnce(e, false)
	e.items.beforeTransact.Store(nil)
	if err != nil || !met {
		t.Fatalf("rewrap: %v, the marker was met: %v", err, met)
	}
	// The gate alone lists the whole prefix in a seal.
	looked := false
	look := func(prefix string) { looked = looked || prefix == "seal/" }
	e.items.beforeQuery.Store(&look)
	if err := f.sealNew(e); err != nil {
		t.Fatal(err)
	}
	if !looked {
		t.Error("the block is settled: it did not look at the store again")
	}
}

// stoppedImport is a store where an import stopped after the first of its calls that leave it as wanted says.
func (x *imported) stoppedImport(t *testing.T, wanted func(*fakeItems) bool) *fakeItems {
	t.Helper()
	for n := 0; ; n++ {
		items := newFakeItems()
		if err := x.tryImport(&stopping{ItemServiceClient: itemsClient(t, items), left: n}); err == nil {
			t.Fatal("no stop leaves the store as wanted")
		}
		if wanted(items) {
			return items
		}
	}
}

// fenceOnly says that an import has written its marker and fence, and no line yet.
func fenceOnly(items *fakeItems) bool {
	return len(items.keysWith(importMarker)) == 2 && len(items.keysWith("")) == 2
}

// linesToo says that an import has written a line beside its marker and fence.
func linesToo(items *fakeItems) bool {
	return len(items.keysWith(importMarker)) == 2 && len(items.keysWith("")) > 2
}

func (x *imported) abort(t *testing.T, items *fakeItems) {
	t.Helper()
	if _, err := wrapsfile.Abort(context.Background(), itemsClient(t, items), x.file, wrapsfile.AbortOptions{}); err != nil {
		t.Errorf("abort: %v", err)
	}
}

// The whole course: an export, an empty store, an import that stops in the middle, a block that refuses, an Abort, the import again, and
// the block opens.
func TestImportStoppedAbortedAndDoneAgain(t *testing.T) {
	x := exported(t)
	items := x.stoppedImport(t, linesToo)
	e := x.block(t, items)
	refusesAll(t, e, x.sealed["t-1"])
	x.abort(t, items)
	if got := values(items); got != "" {
		t.Fatalf("after the Abort:\n%s", got)
	}
	x.importInto(t, itemsClient(t, items))
	if got := values(items); got != x.want {
		t.Errorf("imported again:\n%s\nwant:\n%s", got, x.want)
	}
	x.opensAll(t, e)
}

// The block settles only on an item of the store that is still there after it has read that there is no marker. An Abort that ends
// between those reads leaves an empty store, and the block remembers nothing. A fence item that is there without its marker, removed by
// hand, is not an item of the store either.
func TestImportAbortBetweenTheGatesReads(t *testing.T) {
	x := exported(t)
	for name, c := range map[string]struct {
		stop   func(*fakeItems) bool
		byHand bool
	}{
		"it takes the items of the import with the marker": {stop: fenceOnly},
		"it takes the last lines and the marker":           {stop: linesToo},
		"the marker is removed by hand":                    {stop: fenceOnly, byHand: true},
	} {
		t.Run(name, func(t *testing.T) {
			items := x.stoppedImport(t, c.stop)
			e := x.block(t, items)
			ran := false
			abort := func(key string) {
				if key != importMarker || ran {
					return
				}
				ran = true // the Abort reads the marker too
				if c.byHand {
					items.remove(importMarker)
				} else {
					x.abort(t, items)
				}
			}
			items.beforeGet.Store(&abort)
			if _, err := e.open("t-1", x.sealed["t-1"]); reasonOf(err) != seal.ReasonOpen {
				t.Fatalf("open on the emptied store: %v", err)
			}
			if !ran {
				t.Fatal("the Abort did not run")
			}
			// The next import: a block that had settled would not look for its marker.
			items.set(importMarker)
			_, err := e.open("t-1", x.sealed["t-1"])
			wantImporting(t, "open", err)
		})
	}
}

// An import may keep further items beside its marker, under the marker's key and a slash. The block does not fall over one.
func TestImportItemBesideTheMarker(t *testing.T) {
	const beside = importMarker + "/0123456789abcdef"
	ctx := context.Background()
	for name, underRoot := range map[string]bool{"wrapped": false, "under the root": true} {
		t.Run(name, func(t *testing.T) {
			first := start(t, setup{underRoot: underRoot})
			envl := first.seal(t, "t-1", "p")
			first.items.set(beside)
			first.items.set(importMarker)
			again := setup{underRoot: underRoot, keys: first.keys, items: first.items}
			e := start(t, again)
			for call, err := range keyCalls(e, "t-1", envl) {
				if underRoot && call == "rewrap" {
					continue // refused as under_root whatever the store holds
				}
				wantImporting(t, call, err)
			}
			first.items.remove(importMarker)
			if _, err := e.open("t-1", envl); err != nil {
				t.Errorf("open: %v", err)
			}
			e.seal(t, "t-2", "p")
			if _, err := e.rotate("t-1"); err != nil {
				t.Errorf("rotate: %v", err)
			}
			if _, err := e.client.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: conformance.PurposeSeal, Scope: "t-1", Generation: 1})); err != nil {
				t.Errorf("mark: %v", err)
			}
			if !underRoot {
				rewrap(t, e, false)
			}
			if _, err := e.client.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t-1"})); err != nil {
				t.Errorf("erase: %v", err)
			}
			if got := e.items.keysWith(beside); len(got) != 1 {
				t.Errorf("the item beside the marker: %v", got)
			}
		})
	}
	// With nothing else under the prefix, and no marker: the store is empty for the block, and it serves.
	items := newFakeItems()
	items.set(beside)
	e := start(t, setup{items: items})
	e.seal(t, "t-1", "p")
}

// The gate costs a block three store calls in the calls until it has found an item, and none after.
func TestImportGateCost(t *testing.T) {
	e := start(t, setup{wraps: seal.WrapsProven})
	calls := func() int64 { return e.items.gets.Load() + e.items.queries.Load() + e.items.transacts.Load() }
	count := func(do func()) int64 {
		before := calls()
		do()
		return calls() - before
	}
	if n := calls(); n != 0 {
		t.Fatalf("New made %d store calls", n)
	}
	s1 := e.seal(t, "t-1", "p")
	s2 := e.seal(t, "t-2", "p")
	e.seal(t, "t-3", "p")
	if n := count(func() { e.seal(t, "t-1", "p") }); n != 0 {
		t.Errorf("a seal with a cached key: %d store calls", n)
	}
	if n := count(func() { _, _ = e.open("t-1", s1) }); n != 0 {
		t.Errorf("an open with a cached key: %d store calls", n)
	}
	// A write of a settled block that holds no condition costs one read more, of the marker: here the counter of each seal, its read,
	// that read and its write.
	every := start(t, setup{wraps: seal.WrapsProven, limit: conformance.SealsPerGeneration, reserve: 1})
	every.seal(t, "t-1", "p")
	gets, writes := every.items.gets.Load(), every.items.transacts.Load()
	every.seal(t, "t-1", "p")
	if g, w := every.items.gets.Load()-gets, every.items.transacts.Load()-writes; g != 2 || w != 1 {
		t.Errorf("a reservation: %d reads and %d writes, want 2 and 1", g, w)
	}
	start2 := func() *env {
		return start(t, setup{wraps: seal.WrapsProven, items: e.items, keys: e.keys})
	}
	for name, do := range map[string]func(b *env, scope string, envl []byte){
		"open": func(b *env, scope string, envl []byte) {
			if _, err := b.open(scope, envl); err != nil {
				t.Fatal(err)
			}
		},
		"seal": func(b *env, scope string, _ []byte) { b.seal(t, scope, "p") },
	} {
		b := start2()
		first := count(func() { do(b, "t-1", s1) })
		then := count(func() { do(b, "t-2", s2) })
		t.Logf("%s: %d store calls first, %d after", name, first, then)
		if first-then != 3 {
			t.Errorf("%s: %d store calls first and %d after, want three more", name, first, then)
		}
	}
	b := start2()
	first := count(func() { rewrap(t, b, false) })
	then := count(func() { rewrap(t, b, false) })
	t.Logf("rewrap: %d store calls first, %d after", first, then)
	if first-then != 3 {
		t.Errorf("rewrap: %d store calls first and %d after, want three more", first, then)
	}
}
