package convert_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/call/calltest"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// The clients of this port carry the call: the deadline of the context of a call goes out as Connect-Timeout-Ms and the correlation id
// of the context as its header (docs/call-context.md), for both calls, against a server that records what arrived.
func TestTheClientsCarryTheDeadlineAndTheCorrelationID(t *testing.T) {
	rec := calltest.New(t)
	c := convertv1alpha1connect.NewConvertServiceClient(rec.HTTP(), rec.URL(), call.ClientOptions()...)
	ctx, cancel := context.WithTimeout(call.WithCorrelationID(context.Background(), "convert-1"), 5*time.Second)
	defer cancel()

	_, _ = c.Capabilities(ctx, connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
	rec.AssertCarried(t, "convert-1", 5*time.Second)
	stream := c.Convert(ctx)
	_ = stream.Send(&convertv1alpha1.ConvertRequest{})
	_, _ = stream.CloseAndReceive()
	rec.AssertCarried(t, "convert-1", 5*time.Second)
	if n := len(rec.Sent()); n != 2 {
		t.Fatalf("%d calls reached the recorder, want 2", n)
	}
}
