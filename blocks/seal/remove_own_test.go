package seal_test

// A Rewrap that removes wraps takes none of a key whose wrap for this instance does not open, in the first form as in proven wraps.

import (
	"context"
	"crypto/ecdh"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

// itemsOf is the store's items under a scope, with their values.
func itemsOf(items *fakeItems, scope string) string {
	var out strings.Builder
	for _, k := range items.keysWith("") {
		if !strings.Contains(k, "/"+scope+"/") {
			continue
		}
		items.mu.Lock()
		fmt.Fprintf(&out, "%s %x\n", k, items.items[k].GetValue())
		items.mu.Unlock()
	}
	return out.String()
}

// The pass meets such a wrap before any removal, when it writes the wrap that a listed recipient lacks: the fact is told there too.
func TestRewrapTellsAnOwnFirstFormWrapThatDoesNotOpenWhereARecipientLacksOne(t *testing.T) {
	for how, remove := range map[string]bool{"adding": false, "removing": true} {
		t.Run(how, func(t *testing.T) {
			var r ring
			a := start(t, setup{wraps: seal.WrapsFirstForm, recipients: r.recipients})
			b := start(t, setup{wraps: seal.WrapsFirstForm, recipients: r.recipients, items: a.items})
			r.set(a, b)
			a.seal(t, "t1", "value")
			name := "seal/wrap/t1/" + conformance.PurposeSeal + "/1/" + b.block.Recipient()
			v, _ := item(t, a.items, name)
			w := &sealv1alpha1.DataKeyWrap{}
			if err := proto.Unmarshal(v, w); err != nil {
				t.Fatal(err)
			}
			w.WrappedKey[0] ^= 1
			v, err := proto.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}
			overwrite(t, a.items, name, v)
			c := start(t, setup{wraps: seal.WrapsFirstForm, recipients: r.recipients, items: a.items})
			r.set(b, c)
			var told facts
			again := start(t, setup{wraps: seal.WrapsFirstForm, recipients: r.recipients, items: a.items, keys: b.keys, observe: told.observe})
			before := itemsOf(a.items, "t1")
			_, err = again.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{RemoveUnlisted: remove}))
			refusedAs(t, "a pass with an own wrap that does not open", err, connect.CodeUnavailable, seal.ReasonWrap)
			if itemsOf(a.items, "t1") != before {
				t.Fatal("the key's items were written")
			}
			if told.count(seal.EventUntrusted) != 1 {
				t.Fatalf("%d facts of an untrusted wrap", told.count(seal.EventUntrusted))
			}
		})
	}
}

func TestRewrapRemoveKeepsTheOthersWhereTheOwnFirstFormWrapDoesNotOpen(t *testing.T) {
	for how, spoil := range map[string]func(t *testing.T, b *env, name string) []byte{
		// The wrap of the same scope, purpose and number that another installation made for the same key.
		"copied": func(t *testing.T, b *env, name string) []byte {
			o := start(t, setup{wraps: seal.WrapsFirstForm, keys: b.keys, installation: "other"})
			o.seal(t, "t1", "x")
			v, _ := item(t, o.items, name)
			return v
		},
		"damaged": func(t *testing.T, b *env, name string) []byte {
			v, _ := item(t, b.items, name)
			w := &sealv1alpha1.DataKeyWrap{}
			if err := proto.Unmarshal(v, w); err != nil {
				t.Fatal(err)
			}
			w.WrappedKey[0] ^= 1
			v, err := proto.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}
			return v
		},
	} {
		for mode, form := range map[string]seal.WrapForm{"first form": seal.WrapsFirstForm, "proven": seal.WrapsProven} {
			t.Run(how+", "+mode, func(t *testing.T) {
				var r ring
				a := start(t, setup{wraps: seal.WrapsFirstForm, recipients: r.recipients})
				b := start(t, setup{wraps: seal.WrapsFirstForm, recipients: r.recipients, items: a.items})
				r.set(a, b)
				envl := a.seal(t, "t1", "value")
				a.seal(t, "t2", "value")
				name := "seal/wrap/t1/" + conformance.PurposeSeal + "/1/" + b.block.Recipient()
				good, _ := item(t, a.items, name)
				overwrite(t, a.items, name, spoil(t, b, name))
				r.set(b)
				var told facts
				again := start(t, setup{wraps: form, recipients: r.recipients, items: a.items, keys: b.keys, observe: told.observe,
					formerMakers: []*ecdh.PublicKey{a.block.WrappingKey()}})
				pass := func() error {
					_, err := again.client.Rewrap(context.Background(), connect.NewRequest(&sealv1alpha1.RewrapRequest{RemoveUnlisted: true}))
					return err
				}
				before := itemsOf(a.items, "t1")
				others := "seal/wrap/t2/" + conformance.PurposeSeal + "/1/" + a.block.Recipient()
				for range 2 {
					refusedAs(t, "a pass with an own wrap that does not open", pass(), connect.CodeUnavailable, seal.ReasonWrap)
				}
				if itemsOf(a.items, "t1") != before {
					t.Fatal("the key's items were written")
				}
				if told.count(seal.EventUntrusted) != 1 {
					t.Fatalf("%d facts of an untrusted wrap", told.count(seal.EventUntrusted))
				}
				// The other keys are done.
				if len(a.items.keysWith(others)) != 0 {
					t.Fatal("the wrap of the other key stayed")
				}
				a.block.Forget()
				if got, err := a.open("t1", envl); err != nil || got != "value" {
					t.Fatalf("the other node: %q, %v", got, err)
				}
				// With the own wrap removed the key is left alone, and with it put back the pass ends.
				a.items.remove(name)
				if err := pass(); err != nil {
					t.Fatal(err)
				}
				if len(a.items.keysWith(strings.TrimSuffix(name, b.block.Recipient())+a.block.Recipient())) != 1 {
					t.Fatal("the other node's wrap went")
				}
				overwrite(t, a.items, name, good)
				again.block.Forget()
				if err := pass(); err != nil {
					t.Fatal(err)
				}
				if len(a.items.keysWith(strings.TrimSuffix(name, b.block.Recipient())+a.block.Recipient())) != 0 {
					t.Fatal("the unlisted wrap stayed")
				}
			})
		}
	}
}
