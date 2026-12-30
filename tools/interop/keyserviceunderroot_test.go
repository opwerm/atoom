package interop

// A seal block with its data keys under the root (record 0099), over the root driver atoom.id/key/service and, behind it, the seal block
// of keyservice_test.go: the block that makes data keys needs no key store of its own. The test is here for the same reason as the others.

import (
	"bytes"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/common/call"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"
)

func TestDataKeysUnderARootOfTheKeyService(t *testing.T) {
	s := newKeyService(t)
	s.listen(t, 0)
	purposes := []seal.Purpose{{Name: "sessions", Use: seal.UseSeal, Code: 1}, {Name: "lookup", Use: seal.UseMac}}
	decls := seal.KeyPurposesUnderRoot("", "", purposes)
	for _, d := range decls {
		s.grant("host", "seal", d.Name, true)
		s.grant("host", "open", d.Name, true)
	}
	svc, keys := serviceDriver(t, s, "host", decls...)
	if err := checked(t, svc); err != nil {
		t.Fatal(err)
	}
	store, err := memory.New(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hc, stop := socket.InProcess(store.Handler())
	t.Cleanup(stop)
	items := storev1alpha1connect.NewItemServiceClient(hc, "http://store", call.ClientOptions()...)
	start := func() *seal.Block {
		b, err := seal.New(t.Context(), seal.Options{
			Keys: keys, Items: items, Purposes: purposes, Rules: seal.AllowAll(), Installation: "app",
			DataKeys: seal.DataKeysUnderRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Close)
		return b
	}
	ctx := t.Context()
	sealed := func(b *seal.Block, value string) []byte {
		t.Helper()
		res, err := b.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: "sessions", Scope: "t1", Address: []string{"a"}, Plaintext: []byte(value)}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetEnvelope()
	}
	opened := func(b *seal.Block, envelope []byte, want string) {
		t.Helper()
		res, err := b.Open(ctx, connect.NewRequest(&sealv1alpha1.OpenRequest{Items: []*sealv1alpha1.OpenItem{
			{Purpose: "sessions", Scope: "t1", Address: []string{"a"}, Envelope: envelope},
		}}))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(res.Msg.GetPlaintexts()[0], []byte(want)) {
			t.Fatalf("opened %q, want %q", res.Msg.GetPlaintexts()[0], want)
		}
	}
	hashed := func(b *seal.Block) []byte {
		t.Helper()
		res, err := b.Mac(ctx, connect.NewRequest(&sealv1alpha1.MacRequest{Purpose: "lookup", Scope: "t1", Label: "l", Input: []byte("i")}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetMac()
	}

	a := start()
	first, mac := sealed(a, "one"), hashed(a)
	if _, err := a.Rotate(ctx, connect.NewRequest(&sealv1alpha1.RotateRequest{Purpose: "sessions", Scope: "t1"})); err != nil {
		t.Fatal(err)
	}
	second := sealed(a, "two")

	// A second instance has nothing in memory: every key comes through the driver from the root.
	calls := s.calls.Load()
	b := start()
	opened(b, first, "one")
	opened(b, second, "two")
	if !bytes.Equal(hashed(b), mac) {
		t.Fatal("another hash on the second instance")
	}
	if s.calls.Load() == calls {
		t.Fatal("the second instance asked the key service nothing")
	}
}
