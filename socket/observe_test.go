package socket_test

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/observe"
	"atoom.id/socket"
)

type ends struct {
	mu    sync.Mutex
	sides []string
}

func (e *ends) Start(ctx context.Context, op observe.Op) (context.Context, func(observe.Outcome)) {
	return ctx, func(o observe.Outcome) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.sides = append(e.sides, op.Side.String()+" "+o.Result.String())
	}
}

func (e *ends) take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	got := slices.Sorted(slices.Values(e.sides))
	e.sides = nil
	return got
}

const echoProcedure = "/atoom.test.v1alpha1.EchoService/Echo"

func echoHandler() http.Handler {
	return connect.NewUnaryHandler(echoProcedure,
		func(_ context.Context, r *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
			return connect.NewResponse(r.Msg), nil
		}, codec.HandlerOptions()...)
}

func echoOnce(ctx context.Context, hc *http.Client) error {
	c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](hc, "http://echo"+echoProcedure, call.ClientOptions()...)
	_, err := c.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{}))
	return err
}

// A driver in the process of its host is counted once, on the side of the client.
func TestAnInProcessCallIsObservedOnce(t *testing.T) {
	e := &ends{}
	defer observe.Set(e, nil)()
	hc, stop := socket.InProcess(echoProcedure, echoHandler())
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := echoOnce(ctx, hc); err != nil {
		t.Fatal(err)
	}
	stop() // the server's handlers have returned
	if got, want := e.take(), []string{"client ok"}; !slices.Equal(got, want) {
		t.Errorf("observed %q, want %q", got, want)
	}
}

// Over a real socket both sides are observed, also in one process.
func TestACallOverASocketIsObservedOnBothSides(t *testing.T) {
	e := &ends{}
	defer observe.Set(e, nil)()
	path := filepath.Join(shortDir(t), "s")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sctx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	b, err := socket.Listen(socket.Config{Socket: path})
	if err != nil {
		t.Fatal(err)
	}
	go func() { served <- b.Serve(sctx, echoProcedure, echoHandler()) }()
	if err := echoOnce(ctx, socket.Client(path)); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if got, want := e.take(), []string{"client ok", "server ok"}; !slices.Equal(got, want) {
		t.Errorf("observed %q, want %q", got, want)
	}
}
