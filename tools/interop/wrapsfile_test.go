package interop

// The file of the wraps (atoom.id/blocks/seal/wrapsfile) over what a real seal block wrote into store/memory. The test is here because it
// needs a block and two drivers, which a block may not require.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"
)

// noSnapshot is store/memory as a store with no snapshot: its Export is refused as that of an INTERVAL driver is, and before runs before
// each first page of the wraps.
type noSnapshot struct {
	*memory.Store
	before func()
}

func (s *noSnapshot) Export(context.Context, *connect.Request[storev1alpha1.ExportRequest], *connect.ServerStream[storev1alpha1.ExportResponse]) error {
	return connect.NewError(connect.CodeUnimplemented, errors.New("export"))
}

func (s *noSnapshot) Query(ctx context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	if s.before != nil && string(req.Msg.GetPrefix()) == "seal/wrap2/" && len(req.Msg.GetPageToken()) == 0 {
		s.before()
	}
	return s.Store.Query(ctx, req)
}

func itemClient(t *testing.T, h storev1alpha1connect.ItemServiceHandler) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	path, handler := storev1alpha1connect.NewItemServiceHandler(h)
	hc, stop := socket.InProcess(path, handler)
	t.Cleanup(stop)
	return storev1alpha1connect.NewItemServiceClient(hc, "http://store", call.ClientOptions()...)
}

func TestWrapsFileOverMemory(t *testing.T) {
	ctx := context.Background()
	store, err := memory.New(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	items := itemClient(t, store)

	purposes := []seal.Purpose{{Name: "data", Use: seal.UseSeal, Code: 1}}
	decl := seal.KeyPurposes("", purposes)
	given := map[string]software.Key{}
	for _, d := range decl {
		k, err := software.NewKey(d.Algorithm)
		if err != nil {
			t.Fatal(err)
		}
		given[d.Name] = k
	}
	driver, err := software.New(software.Options{Purposes: decl, Keys: given, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	khc, kstop := socket.InProcess(driver.Handler())
	t.Cleanup(kstop)

	recoveryPrivate, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	recovery := recoveryPrivate.PublicKey()
	var main *ecdh.PublicKey
	block, err := seal.New(ctx, seal.Options{
		Keys:  keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items: items, Installation: "site-1", Purposes: purposes, Rules: seal.AllowAll(), Wraps: seal.WrapsProven,
		Recipients: func(context.Context) ([]*ecdh.PublicKey, error) { return []*ecdh.PublicKey{main, recovery}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(block.Close)
	main = block.WrappingKey()
	bhc, bstop := socket.InProcess(block.Handler())
	t.Cleanup(bstop)
	client := sealv1alpha1connect.NewSealServiceClient(bhc, "http://seal", call.ClientOptions()...)

	var sealed []*sealv1alpha1.OpenItem
	sealUnder := func(scope string) {
		t.Helper()
		res, err := client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: "data", Scope: scope, Address: []string{"a"}, Plaintext: []byte("v")}))
		if err != nil {
			t.Fatal(err)
		}
		sealed = append(sealed, &sealv1alpha1.OpenItem{Purpose: "data", Scope: scope, Address: []string{"a"}, Envelope: res.Msg.GetEnvelope()})
	}
	rotate := func(scope string) {
		t.Helper()
		if _, err := client.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "data", Scope: scope})); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{"", "t-1", "t-2"} {
		sealUnder(scope)
	}
	rotate("t-1")
	if _, err := client.MarkCompromised(ctx, connect.NewRequest(&sealv1alpha1.MarkCompromisedRequest{Purpose: "data", Scope: "t-2", Generation: 1})); err != nil {
		t.Fatal(err)
	}

	options := wrapsfile.ExportOptions{
		Installation: "site-1", Keys: []*ecdh.PublicKey{main}, Require: []*ecdh.PublicKey{recovery}, NoChanges: true,
	}
	// What a check of a backup reads: the recovery key alone, no private key and no store.
	expect := wrapsfile.Expect{Installation: "site-1", Recipients: []*ecdh.PublicKey{recovery}, FormerMakers: []*ecdh.PublicKey{main}}
	export := func(items storev1alpha1connect.ItemServiceClient) ([]byte, wrapsfile.Report, error) {
		var w bytes.Buffer
		report, err := wrapsfile.Export(ctx, items, &w, options)
		return w.Bytes(), report, err
	}

	file, report, err := export(items)
	if err != nil {
		t.Fatal(err)
	}
	// Five data keys (the installation's, t-1 twice, t-2 twice: the mark rotates), each for two recipients, and the mark.
	if report.Wraps != 10 || report.Marks != 1 || report.Skipped != (wrapsfile.Skipped{}) {
		t.Fatalf("report %+v", report)
	}
	read, err := wrapsfile.Read(bytes.NewReader(file), expect)
	if err != nil {
		t.Fatal(err)
	}
	if read.Report.Wraps != 5 || read.Report.Marks != 1 || read.Report.Skipped.Unlisted != 5 {
		t.Fatalf("read %+v", read.Report)
	}

	// Imported into an empty store, the block with the same key opens there what was sealed, and the mark stays.
	whole, err := wrapsfile.Read(bytes.NewReader(file), wrapsfile.Expect{Installation: "site-1", Recipients: []*ecdh.PublicKey{main, recovery}})
	if err != nil {
		t.Fatal(err)
	}
	target := memoryItems(t)
	if _, err := doImport(target, whole); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"seal/wrap2/", "seal/mark2/"} {
		if !maps.Equal(dump(t, target, prefix), dump(t, items, prefix)) {
			t.Fatalf("other items under %s", prefix)
		}
	}
	restored, err := seal.New(ctx, seal.Options{
		Keys:  keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items: target, Installation: "site-1", Purposes: purposes, Rules: seal.AllowAll(), Wraps: seal.WrapsProven,
		Recipients: func(context.Context) ([]*ecdh.PublicKey, error) { return []*ecdh.PublicKey{main, recovery}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	rhc, rstop := socket.InProcess(restored.Handler())
	t.Cleanup(rstop)
	opened, err := sealv1alpha1connect.NewSealServiceClient(rhc, "http://seal", call.ClientOptions()...).Open(ctx, connect.NewRequest(&sealv1alpha1.OpenRequest{Items: sealed}))
	if err != nil || len(opened.Msg.GetPlaintexts()) != len(sealed) {
		t.Fatalf("open after the import: %v", err)
	}

	// One octet of a wrap changed and the sum made again: Read and Import take the file, as neither opens a wrap, and the block finds it
	// at the first open.
	lines := strings.SplitAfter(string(file), "\n")
	lines = lines[:len(lines)-2] // without the end line and what is after its end of line
	changed := false
	for i, line := range lines {
		if !changed && strings.HasPrefix(line, `{"wrap":{"scope":"-",`) && strings.Contains(line, `"recipient":"`+block.Recipient()+`"`) {
			at := strings.Index(line, `"wrapped":"`) + len(`"wrapped":"`)
			other := "A"
			if line[at] == 'A' {
				other = "B"
			}
			lines[i], changed = line[:at]+other+line[at+1:], true
		}
	}
	if !changed {
		t.Fatal("no wrap of the installation's own scope for the block")
	}
	body := strings.Join(lines, "")
	sum := sha256.Sum256([]byte(body))
	forged, err := wrapsfile.Read(strings.NewReader(fmt.Sprintf("%s{\"end\":\"%s\"}\n", body, hex.EncodeToString(sum[:]))),
		wrapsfile.Expect{Installation: "site-1", Recipients: []*ecdh.PublicKey{main, recovery}})
	if err != nil {
		t.Fatal(err)
	}
	target = memoryItems(t)
	if _, err := doImport(target, forged); err != nil {
		t.Fatal(err)
	}
	var untrusted []seal.Event
	deceived, err := seal.New(ctx, seal.Options{
		Keys:  keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items: target, Installation: "site-1", Purposes: purposes, Rules: seal.AllowAll(), Wraps: seal.WrapsProven,
		Recipients: func(context.Context) ([]*ecdh.PublicKey, error) { return []*ecdh.PublicKey{main, recovery}, nil },
		Observe: func(_ context.Context, e seal.Event) {
			if e.Action == seal.EventUntrusted {
				untrusted = append(untrusted, e)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(deceived.Close)
	dhc, dstop := socket.InProcess(deceived.Handler())
	t.Cleanup(dstop)
	// The first envelope is that of the installation's own scope.
	_, err = sealv1alpha1connect.NewSealServiceClient(dhc, "http://seal", call.ClientOptions()...).Open(ctx,
		connect.NewRequest(&sealv1alpha1.OpenRequest{Items: sealed[:1]}))
	if err == nil || len(untrusted) != 1 || untrusted[0].Scope != "" || untrusted[0].Generation != 1 {
		t.Fatalf("a changed wrap: %v, facts %+v", err, untrusted)
	}

	// The same file from two passes, where nothing changes.
	without := &noSnapshot{Store: store}
	again, _, err := export(itemClient(t, without))
	if err != nil || !bytes.Equal(again, file) {
		t.Fatalf("two passes give another file: %v", err)
	}

	// Between the passes the block makes a new scope and rotates: taken. It erases a scope: the export fails.
	passes := 0
	change := func() {}
	without.before = func() {
		if passes++; passes == 2 {
			change()
		}
	}
	change = func() { sealUnder("t-3"); rotate("t-1") }
	_, report, err = export(itemClient(t, without))
	if err != nil || report.Wraps != 14 {
		t.Fatalf("new keys between the passes: %+v, %v", report, err)
	}
	passes = 0
	change = func() {
		if _, err := client.Erase(ctx, connect.NewRequest(&sealv1alpha1.EraseRequest{Scope: "t-2"})); err != nil {
			t.Error(err)
		}
		sealUnder("t-2")
	}
	_, _, err = export(itemClient(t, without))
	var r *wrapsfile.Refusal
	if !errors.As(err, &r) || r.Reason != wrapsfile.ReasonChanged {
		t.Fatalf("an erase and a remake between the passes: %v", err)
	}
}
