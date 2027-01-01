package socket

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/refusal"
)

// An Accept that waits for a place ends as soon as the listener is closed: it does not wait for a place to be freed.
func TestAnAcceptThatWaitsForAPlaceEndsWhenTheListenerIsClosed(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := newGate(below, 1, -1, slog.New(slog.DiscardHandler))
	for range 2 {
		c, err := net.Dial("tcp", below.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
	}
	first, err := g.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	done := make(chan error, 1)
	go func() {
		_, err := g.Accept()
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the second Accept did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Accept did not end")
	}
}

// countingRefusal refuses every call with its word and counts how often it is asked.
type countingRefusal struct{ asked atomic.Int32 }

func (a *countingRefusal) Authenticate(context.Context, http.Header, *tls.ConnectionState) (Workload, error) {
	a.asked.Add(1)
	return Workload{}, errors.New("expired")
}

// A call that is not examined has the reason "not_examined" in all three protocols, with the code and the message of before; the
// authenticator is not asked, nothing is logged and the observer is not told. A call that is examined keeps its own reason.
func TestACallThatIsNotExaminedSaysSoByItsReason(t *testing.T) {
	for _, c := range []struct {
		name     string
		atTheEnd bool
	}{{"at the end", true}, {"examined", false}} {
		t.Run(c.name, func(t *testing.T) {
			// A connection that is not accepted; at the end it had its last refused call.
			n := &gated{g: &gate{}, admitted: make(chan struct{}), spent: make(chan struct{}), freed: make(chan struct{}), gone: make(chan struct{})}
			if c.atTheEnd {
				n.calls = callsOfOne
				close(n.spent)
			}
			var logged bytes.Buffer
			var told atomic.Int32
			auth := &countingRefusal{}
			g := netGuard{auth: auth, onRefused: func(Refused) { told.Add(1) }, log: slog.New(slog.NewTextHandler(&logged, nil))}
			h := g.middleware(newDenyHandlers(), http.NotFoundHandler())
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), gatedKey{}, n)))
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			code, reason := connect.CodeUnavailable, ReasonNotExamined
			if !c.atTheEnd {
				code, reason = connect.CodeUnauthenticated, ReasonToken
			}
			for protocol, opts := range map[string][]connect.ClientOption{
				"connect": nil, "grpc": {connect.WithGRPC()}, "grpc-web": {connect.WithGRPCWeb()},
			} {
				client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](srv.Client(), srv.URL+"/test.v1.Test/Ask", opts...)
				_, unary := client.CallUnary(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{}))
				stream := client.CallClientStream(context.Background())
				_ = stream.Send(&commonv1alpha1.Refusal{})
				_, streamed := stream.CloseAndReceive()
				for shape, err := range map[string]error{"unary": unary, "stream": streamed} {
					var cerr *connect.Error
					if !errors.As(err, &cerr) || cerr.Code() != code {
						t.Fatalf("%s %s: %v; want %v", protocol, shape, err, code)
					}
					if got, ok := refusal.Reason(err); !ok || got != reason {
						t.Errorf("%s %s: reason %q; want %q (%v)", protocol, shape, got, reason, err)
					}
					if c.atTheEnd && cerr.Message() != "not examined: try again on a new connection" {
						t.Errorf("%s %s: message %q", protocol, shape, cerr.Message())
					}
				}
			}
			asked := int32(6)
			if c.atTheEnd {
				asked = 0
			}
			if auth.asked.Load() != asked || told.Load() != asked || (logged.Len() == 0) != c.atTheEnd {
				t.Errorf("asked %d times, observer told %d times, logged %q", auth.asked.Load(), told.Load(), logged.String())
			}
		})
	}
}

// A call that its client gave up before its turn is not examined and takes no room.
func TestACallGivenUpBeforeItsTurnIsNotExamined(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n := &gated{g: &gate{}}
	if n.examine(ctx) || n.calls != 0 {
		t.Errorf("examined, %d calls counted", n.calls)
	}
}
