// Package marker is the item that stands in a store while an import of a file of wraps is not finished (package
// atoom.id/blocks/seal/wrapsfile, record 0103): what the import writes, and the block will ask for.
package marker

import (
	"context"

	"connectrpc.com/connect"

	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// Key is the key of the marker under the block's prefix (seal.Options.KeyPrefix, with its '/').
func Key(prefix string) []byte { return []byte(prefix + "import") }

// Present says whether a marker item is there, at a linearizable read. Any item at the key is one, whatever its value holds. An error is
// a store call that failed: the caller does not know.
func Present(ctx context.Context, items storev1alpha1connect.ItemServiceClient, prefix string) (bool, error) {
	_, err := items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: Key(prefix), Linearizable: true}))
	switch {
	case err == nil:
		return true, nil
	case connect.CodeOf(err) == connect.CodeNotFound:
		return false, nil
	}
	return false, err
}
