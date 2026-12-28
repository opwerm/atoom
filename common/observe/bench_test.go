package observe_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/observe"
)

const benchProcedure = "/atoom.test.v1alpha1.EchoService/Echo"

// handlerTripper answers a request with the handler, in the goroutine of the caller: no connection, so the numbers of a benchmark
// are those of the two sides of a call.
type handlerTripper struct{ h http.Handler }

func (t handlerTripper) Do(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	t.h.ServeHTTP(w, r)
	return w.Result(), nil
}

// benchUnary is one unary call with the options of atoom on both sides.
func benchUnary(b *testing.B) {
	h := connect.NewUnaryHandler(benchProcedure,
		func(_ context.Context, r *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
			return connect.NewResponse(r.Msg), nil
		}, codec.HandlerOptions()...)
	c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](handlerTripper{h}, "http://x"+benchProcedure, call.ClientOptions()...)
	ctx := context.Background()
	msg := &commonv1alpha1.Refusal{Reason: "x"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.CallUnary(ctx, connect.NewRequest(msg)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUnaryNoObserver(b *testing.B) { benchUnary(b) }

type doNothing struct{}

func (doNothing) Start(ctx context.Context, _ observe.Op) (context.Context, func(observe.Outcome)) {
	return ctx, func(observe.Outcome) {}
}

func BenchmarkUnaryDoNothingObserver(b *testing.B) {
	defer observe.Set(doNothing{}, nil)()
	benchUnary(b)
}
