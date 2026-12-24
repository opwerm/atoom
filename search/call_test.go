package search_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/call/calltest"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
)

// The clients of this port carry the call: the deadline of the context of a call goes out as Connect-Timeout-Ms and the correlation id
// of the context as its header (docs/call-context.md), for every call of both services, against a server that records what arrived.
func TestTheClientsCarryTheDeadlineAndTheCorrelationID(t *testing.T) {
	rec := calltest.New(t)
	w := searchv1alpha1connect.NewSearchWriteServiceClient(rec.HTTP(), rec.URL(), call.ClientOptions()...)
	r := searchv1alpha1connect.NewSearchReadServiceClient(rec.HTTP(), rec.URL(), call.ClientOptions()...)
	ctx, cancel := context.WithTimeout(call.WithCorrelationID(context.Background(), "search-1"), 5*time.Second)
	defer cancel()

	_, _ = w.GetCursor(ctx, connect.NewRequest(&searchv1alpha1.GetCursorRequest{}))
	rec.AssertCarried(t, "search-1", 5*time.Second)
	_, _ = w.Apply(ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{}))
	rec.AssertCarried(t, "search-1", 5*time.Second)
	_, _ = r.Search(ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{}))
	rec.AssertCarried(t, "search-1", 5*time.Second)
	if n := len(rec.Sent()); n != 3 {
		t.Fatalf("%d calls reached the recorder, want 3", n)
	}

	// Without either, nothing goes out.
	_, _ = w.GetCursor(context.Background(), connect.NewRequest(&searchv1alpha1.GetCursorRequest{}))
	rec.AssertBare(t)
}
