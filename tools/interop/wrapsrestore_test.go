package interop

// The course of blocks/seal/docs/wraps-file.md, "To restore", with real blocks: the main key is lost, the store is emptied, the file is
// imported, the recovery key alone opens every value, and a new main key takes over.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/blocks/seal/wrapsfile"
	"atoom.id/common/call"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/software"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// restorePurposes are a sealed value, a keyed hash and a keyed hash by a month that the caller names.
func restorePurposes(replace bool) []seal.Purpose {
	return []seal.Purpose{
		{Name: "data", Use: seal.UseSeal, Code: 1},
		{Name: "idx", Use: seal.UseMac},
		{Name: "month", Use: seal.UseMac, CallerGeneration: true, ReplaceUntrusted: replace},
	}
}

// oneMachine is a key driver with a wrapping key of its own: a main machine, or the recovery key.
func oneMachine(t *testing.T) keyv1alpha1connect.KeyStoreServiceClient {
	t.Helper()
	decl := seal.KeyPurposes("", restorePurposes(false))
	given := map[string]software.Key{}
	for _, d := range decl {
		k, err := software.NewKey(d.Algorithm)
		if err != nil {
			t.Fatal(err)
		}
		given[d.Name] = k
	}
	d, err := software.New(software.Options{Purposes: decl, Keys: given, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(d.Handler())
	t.Cleanup(stop)
	return keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key", call.ClientOptions()...)
}

// instance is a running block and its client.
type instance struct {
	*seal.Block
	c sealv1alpha1connect.SealServiceClient
}

// startInstance starts a block. With others, its recipients are itself and they; else itself alone.
func startInstance(t *testing.T, keys keyv1alpha1connect.KeyStoreServiceClient, items storev1alpha1connect.ItemServiceClient, replace bool, others, former []*ecdh.PublicKey) instance {
	t.Helper()
	var own *ecdh.PublicKey
	o := seal.Options{
		Keys: keys, Items: items, Installation: "site-1", Purposes: restorePurposes(replace), Rules: seal.AllowAll(), Wraps: seal.WrapsProven,
		FormerMakers: former,
	}
	if others != nil {
		o.Recipients = func(context.Context) ([]*ecdh.PublicKey, error) {
			return append([]*ecdh.PublicKey{own}, others...), nil
		}
	}
	b, err := seal.New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	own = b.WrappingKey()
	t.Cleanup(b.Close)
	hc, stop := socket.InProcess(b.Handler())
	t.Cleanup(stop)
	return instance{b, sealv1alpha1connect.NewSealServiceClient(hc, "http://seal", call.ClientOptions()...)}
}

func (b instance) sealIn(t *testing.T, scope string) *sealv1alpha1.OpenItem {
	t.Helper()
	res, err := b.c.Seal(context.Background(), connect.NewRequest(&sealv1alpha1.SealRequest{
		Purpose: "data", Scope: scope, Address: []string{"a"}, Plaintext: []byte("v"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return &sealv1alpha1.OpenItem{Purpose: "data", Scope: scope, Address: []string{"a"}, Envelope: res.Msg.GetEnvelope()}
}

func (b instance) open(items ...*sealv1alpha1.OpenItem) error {
	_, err := b.c.Open(context.Background(), connect.NewRequest(&sealv1alpha1.OpenRequest{Items: items}))
	return err
}

func (b instance) mac(purpose, scope string, generation uint32, existing bool) ([]byte, error) {
	res, err := b.c.Mac(context.Background(), connect.NewRequest(&sealv1alpha1.MacRequest{
		Purpose: purpose, Scope: scope, Label: "l", Input: []byte("x"), Generation: generation, Existing: existing,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetMac(), nil
}

// withoutCounters is what the store holds, but the counters of the seal limit, which a Seal that is refused may have moved.
func withoutCounters(t *testing.T, items storev1alpha1connect.ItemServiceClient) map[string]string {
	t.Helper()
	out := dump(t, items, "seal/")
	maps.DeleteFunc(out, func(k, _ string) bool { return strings.HasPrefix(k, "seal/count2/") })
	return out
}

// written is what a store holds that the restore course is checked against.
type written struct {
	sealed     []*sealv1alpha1.OpenItem
	idx, month []byte
}

// opens holds an instance to every value and both hashes, as they were written.
func (w written) opens(t *testing.T, b instance) {
	t.Helper()
	if err := b.open(w.sealed...); err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := b.mac("idx", "t-1", 0, true); err != nil || !bytes.Equal(got, w.idx) {
		t.Fatalf("idx: %v", err)
	}
	if got, err := b.mac("month", "", 202701, true); err != nil || !bytes.Equal(got, w.month) {
		t.Fatalf("month: %v", err)
	}
}

func restoreCourse(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient) {
	ctx := context.Background()
	mainKeys, recoveryKeys, newKeys := oneMachine(t), oneMachine(t), oneMachine(t)
	// The public keys, as a host keeps them outside the store.
	recovery := startInstance(t, recoveryKeys, memoryItems(t), false, nil, nil).WrappingKey()
	newMain := startInstance(t, newKeys, memoryItems(t), false, nil, nil).WrappingKey()

	// The store as the main machine wrote it, and the copy.
	items := target(t)
	a := startInstance(t, mainKeys, items, false, []*ecdh.PublicKey{recovery}, nil)
	main := a.WrappingKey()
	w := written{sealed: []*sealv1alpha1.OpenItem{a.sealIn(t, ""), a.sealIn(t, "t-1"), a.sealIn(t, "t-2")}}
	if _, err := a.c.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "data", Scope: "t-1"})); err != nil {
		t.Fatal(err)
	}
	w.sealed = append(w.sealed, a.sealIn(t, "t-1"))
	if _, err := a.c.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: "data", Scope: "t-2", Generation: 1})); err != nil {
		t.Fatal(err)
	}
	var err error
	if w.idx, err = a.mac("idx", "t-1", 0, false); err != nil {
		t.Fatal(err)
	}
	if w.month, err = a.mac("month", "", 202701, false); err != nil {
		t.Fatal(err)
	}
	a.Close()
	export := func(from storev1alpha1connect.ItemServiceClient, pages bool, keys ...*ecdh.PublicKey) ([]byte, wrapsfile.Report) {
		t.Helper()
		var out bytes.Buffer
		report, err := wrapsfile.Export(ctx, from, &out, wrapsfile.ExportOptions{
			Installation: "site-1", Keys: keys, Require: []*ecdh.PublicKey{recovery}, NoChanges: true, Pages: pages,
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.Bytes(), report
	}
	file, report := export(items, false, main)
	read := func(x wrapsfile.Expect) *wrapsfile.File {
		t.Helper()
		x.Installation, x.Sum = "site-1", report.Sum
		f, err := wrapsfile.Read(bytes.NewReader(file), x)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// Erase of every scope leaves nothing under the prefix, marks and counters included.
	e := startInstance(t, mainKeys, items, false, []*ecdh.PublicKey{recovery}, nil)
	for _, scope := range []string{"", "t-1", "t-2"} {
		if _, err := e.c.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: scope})); err != nil {
			t.Fatal(err)
		}
	}
	e.Close()
	holds(t, items, map[string]string{})

	// An import stopped after each of its calls in turn: a block refuses the half-imported store, and Abort leaves it empty.
	whole := read(wrapsfile.Expect{Recipients: []*ecdh.PublicKey{main, recovery}})
	for stop := 1; ; stop++ {
		_, err := doImport(&hooked{ItemServiceClient: items, stop: stop}, whole)
		if err == nil {
			break
		}
		if state(t, items) == nil {
			// Nothing was written yet, or the import is whole and the answer of the removal of its marker was lost.
			for k := range dump(t, items, "seal/") {
				removeItem(t, items, k)
			}
			continue
		}
		b := startInstance(t, mainKeys, items, false, []*ecdh.PublicKey{recovery}, nil)
		if err := b.open(w.sealed[0]); err == nil || !strings.Contains(err.Error(), "importing") {
			t.Fatalf("stop %d: open %v", stop, err)
		}
		b.Close()
		if _, err := doAbort(items, whole); err != nil {
			t.Fatalf("stop %d: %v", stop, err)
		}
		holds(t, items, map[string]string{})
	}
	// The whole file was taken, so a second export is the same file, by a snapshot where there is one and by pages.
	for _, pages := range []bool{false, true} {
		if again, _ := export(items, pages, main); !bytes.Equal(again, file) {
			t.Fatalf("a second export differs (pages %v)", pages)
		}
	}

	// The main key is lost: an empty store, and the file read with the recovery key alone.
	restored := target(t)
	if _, err := doImport(restored, read(wrapsfile.Expect{Recipients: []*ecdh.PublicKey{recovery}, FormerMakers: []*ecdh.PublicKey{main}})); err != nil {
		t.Fatal(err)
	}
	imported := dump(t, restored, "seal/")
	r := startInstance(t, recoveryKeys, restored, false, []*ecdh.PublicKey{newMain}, []*ecdh.PublicKey{main})
	w.opens(t, r)
	if res, err := r.c.Rewrap(ctx, connect.NewRequest(&sealv1alpha1.RewrapRequest{RemoveUnlisted: true})); err != nil || res.Msg.GetWritten() == 0 {
		t.Fatalf("rewrap: %v", err)
	}
	r.Close()

	// The new main key, with no former maker: the recovery key is a recipient and is not running.
	n := startInstance(t, newKeys, restored, false, []*ecdh.PublicKey{recovery}, nil)
	w.opens(t, n)
	if _, err := n.c.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "data", Scope: "t-1"})); err != nil {
		t.Fatal(err)
	}
	n.Close()
	export(restored, false, newMain) // without the old key

	// The same restored store without the old main key in FormerMakers.
	for _, c := range []struct {
		name                         string
		replace, rewrapFirst, former bool
	}{
		{name: "no former maker"},
		{name: "ReplaceUntrusted", replace: true},
		{name: "ReplaceUntrusted after a Rewrap", replace: true, rewrapFirst: true},
		{name: "ReplaceUntrusted with the former maker", replace: true, former: true},
	} {
		st := target(t)
		for k, v := range imported {
			putItem(t, st, k, []byte(v))
		}
		var former []*ecdh.PublicKey
		if c.former {
			former = []*ecdh.PublicKey{main}
		}
		b := startInstance(t, recoveryKeys, st, c.replace, nil, former)
		if c.rewrapFirst {
			// It succeeds and mends nothing.
			res, err := b.c.Rewrap(ctx, connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
			if err != nil || res.Msg.GetWritten() != 0 {
				t.Fatalf("%s: rewrap %v", c.name, err)
			}
		}
		if c.former {
			w.opens(t, b)
		} else {
			before := withoutCounters(t, st)
			_, month := b.mac("month", "", 202701, true)
			_, idx := b.mac("idx", "t-1", 0, false)
			_, sealed := b.c.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: "data", Scope: "t-1", Address: []string{"a"}, Plaintext: []byte("v")}))
			for call, err := range map[string]error{"open": b.open(w.sealed[1]), "month, existing": month, "idx": idx, "seal": sealed} {
				if err == nil || connect.CodeOf(err) != connect.CodeUnavailable {
					t.Fatalf("%s: %s: %v", c.name, call, err)
				}
			}
			if !maps.Equal(withoutCounters(t, st), before) {
				t.Fatalf("%s: the store was changed", c.name)
			}
			got, err := b.mac("month", "", 202701, false)
			changed := !maps.Equal(withoutCounters(t, st), before)
			switch {
			case c.replace && (err != nil || bytes.Equal(got, w.month) || !changed):
				t.Fatalf("%s: the wrap was not written over: %v", c.name, err)
			case !c.replace && (err == nil || changed):
				t.Fatalf("%s: a call that names no existing key: %v", c.name, err)
			}
		}
		b.Close()
	}
}

func TestWrapsRestoreOverMemory(t *testing.T) { restoreCourse(t, memoryItems) }
