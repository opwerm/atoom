package seal_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

type callKey struct{}

// The event of a make reaches Observe with the values of the context of the call that made the key. The block is called directly, so that
// the value of the context is not lost on a wire.
func TestTheMakeOfAKeyIsObservedWithTheValuesOfTheCall(t *testing.T) {
	var seen []any
	e := start(t, setup{observe: func(ctx context.Context, ev seal.Event) {
		if ev.Action == seal.EventMake {
			seen = append(seen, ctx.Value(callKey{}))
		}
	}})
	for _, call := range []string{"first", "second"} {
		ctx := context.WithValue(t.Context(), callKey{}, call)
		if _, err := e.block.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{
			Purpose: conformance.PurposeSeal, Scope: "observed", Address: []string{"a"}, Plaintext: []byte("v"),
		})); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 1 || seen[0] != "first" {
		t.Fatalf("the values seen: %v, want the first call's alone", seen)
	}
}
