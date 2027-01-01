package interop

// The most recipients of a seal block over a store: the wraps of a key go into one transaction, beside the condition that no import is
// unfinished. The test is here because it needs a block and drivers, which a block may not require.

import (
	"context"
	"crypto/ecdh"
	"log/slog"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/software"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// recipientsBlock is a block over a store whose list of recipients is the block's own key and as many others as count says.
func recipientsBlock(t *testing.T, items storev1alpha1connect.ItemServiceClient) (client sealv1alpha1connect.SealServiceClient, count func(int)) {
	t.Helper()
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
	others := manyKeys(t, 200)
	total := 1
	var block *seal.Block
	block, err = seal.New(context.Background(), seal.Options{
		Keys:  keyv1alpha1connect.NewKeyStoreServiceClient(khc, "http://key", call.ClientOptions()...),
		Items: items, Installation: "site-1", Purposes: purposes, Rules: seal.AllowAll(), Wraps: seal.WrapsProven,
		Recipients: func(context.Context) ([]*ecdh.PublicKey, error) {
			return append([]*ecdh.PublicKey{block.WrappingKey()}, others[:total-1]...), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(block.Close)
	bhc, bstop := socket.InProcess(block.Handler())
	t.Cleanup(bstop)
	return sealv1alpha1connect.NewSealServiceClient(bhc, "http://seal", call.ClientOptions()...), func(n int) { total = n }
}

// mostRecipients holds that a first make takes most recipients and a Rewrap that adds all the others to a key takes mostRewrap, and that
// one more is refused with the block's reason and leaves nothing of it behind.
func mostRecipients(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient, most, mostRewrap int) {
	t.Helper()
	ctx := context.Background()
	sealUnder := func(client sealv1alpha1connect.SealServiceClient, scope string) error {
		_, err := client.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: "data", Scope: scope, Address: []string{"a"}, Plaintext: []byte("v")}))
		return err
	}
	refused := func(err error) {
		t.Helper()
		reason, _ := refusal.Reason(err)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || reason != seal.ReasonRecipients {
			t.Errorf("one recipient too many: %v", err)
		}
	}
	t.Run("first make", func(t *testing.T) {
		items := target(t)
		client, count := recipientsBlock(t, items)
		count(most + 1)
		refused(sealUnder(client, "s"))
		if got := dump(t, items, "seal/"); len(got) != 0 {
			t.Errorf("%d items left", len(got))
		}
		count(most)
		if err := sealUnder(client, "s"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rewrap", func(t *testing.T) {
		items := target(t)
		client, count := recipientsBlock(t, items)
		if err := sealUnder(client, "s"); err != nil {
			t.Fatal(err)
		}
		before := len(dump(t, items, "seal/"))
		rewrap := func() (*connect.Response[sealv1alpha1.RewrapResponse], error) {
			return client.Rewrap(ctx, connect.NewRequest(&sealv1alpha1.RewrapRequest{}))
		}
		count(mostRewrap + 1)
		_, err := rewrap()
		refused(err)
		if n := len(dump(t, items, "seal/")); n != before {
			t.Errorf("%d items after the refused pass, %d before", n, before)
		}
		count(mostRewrap)
		res, err := rewrap()
		if err != nil || int(res.Msg.GetWritten()) != mostRewrap-1 {
			t.Fatalf("rewrap: %v %v", res, err)
		}
	})
}

// The contract's 256 operations: two for each wrap that is written, a condition and a put, and the condition on the marker. A Rewrap has
// one condition on the block's own wrap in place of the two.
func TestSealRecipientsOverMemory(t *testing.T) { mostRecipients(t, memoryItems, 127, 128) }

func TestSealRecipientsOverPostgres(t *testing.T) { mostRecipients(t, postgresItems, 127, 128) }

// DynamoDB takes 100 writes: one for each wrap and one for the condition on the marker.
func TestSealRecipientsOverDynamoDB(t *testing.T) { mostRecipients(t, dynamodbItems, 99, 99) }
