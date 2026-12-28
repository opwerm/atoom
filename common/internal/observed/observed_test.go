package observed_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/internal/observed"
	"atoom.id/common/observe"
)

type handlerConn struct{ connect.StreamingHandlerConn }

func (handlerConn) Spec() connect.Spec {
	return connect.Spec{Procedure: "/a.B/C", StreamType: connect.StreamTypeBidi}
}

type clientConn struct{ connect.StreamingClientConn }

// calls makes one call of each kind, without the interceptor and through it. The functions called allocate nothing.
func calls(i connect.Interceptor) (plain, through map[string]func()) {
	ctx := context.Background()
	req := connect.NewRequest(&commonv1alpha1.Refusal{})
	conn := &handlerConn{}
	cconn := &clientConn{}
	spec := connect.Spec{Procedure: "/a.B/C", IsClient: true, StreamType: connect.StreamTypeBidi}
	unary := func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) { return nil, nil }
	handler := func(context.Context, connect.StreamingHandlerConn) error { return nil }
	client := func(context.Context, connect.Spec) connect.StreamingClientConn { return cconn }
	u, h, c := i.WrapUnary(unary), i.WrapStreamingHandler(handler), i.WrapStreamingClient(client)
	plain = map[string]func(){
		"unary":          func() { _, _ = unary(ctx, req) },
		"handler stream": func() { _ = handler(ctx, conn) },
		"client stream":  func() { _ = client(ctx, spec) },
	}
	through = map[string]func(){
		"unary":          func() { _, _ = u(ctx, req) },
		"handler stream": func() { _ = h(ctx, conn) },
		"client stream":  func() { _ = c(ctx, spec) },
	}
	return plain, through
}

// Without an observer the interceptor costs no allocation. It reads no clock at any time: the hook takes no time of its own.
func TestNoObserverAllocatesNothing(t *testing.T) {
	defer observe.Set(nil, nil)()
	plain, through := calls(observed.Interceptor())
	for name, f := range through {
		if before, after := testing.AllocsPerRun(100, plain[name]), testing.AllocsPerRun(100, f); after != before {
			t.Errorf("%s: %v allocations, %v without the interceptor", name, after, before)
		}
	}
}
