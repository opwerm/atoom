package nats_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go/jetstream"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/gen/atoom/transport/v1alpha1/transportv1alpha1connect"
	"atoom.id/transport/nats"
)

func capabilities(c transportv1alpha1connect.TransportServiceClient) (*transportv1alpha1.CapabilitiesResponse, error) {
	resp, err := c.Capabilities(context.Background(), connect.NewRequest(&transportv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// noStream fails the test when the driver made the stream.
func noStream(t *testing.T, js jetstream.JetStream) {
	t.Helper()
	if _, err := js.Stream(context.Background(), "LOG"); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Fatalf("the stream: %v; want it not made", err)
	}
}

func TestCapabilitiesSaysTheEmitterAndTheBoundAndMakesNothing(t *testing.T) {
	js, _, _ := server(t, "")
	c, _ := mount(t, natsOpts(js))
	got, err := capabilities(c)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetEmitter() != "test@host" || got.GetMaxMessageBytes() != nats.MessageMax {
		t.Fatalf("%v", got)
	}
	noStream(t, js)
	// The name said is the name delivered.
	emit(t, c, msg("a"))
	if d := receive(t, c).take(t, 1)[0]; d.GetEmitter() != got.GetEmitter() {
		t.Fatalf("delivered as %q, said %q", d.GetEmitter(), got.GetEmitter())
	}

	opts := natsOpts(js)
	opts.MessageMax = 100
	small, _ := mount(t, opts)
	if got, err := capabilities(small); err != nil || got.GetMaxMessageBytes() != 100 {
		t.Fatalf("%v %v", got, err)
	}
}

// A name the host cannot give, an empty one and one over 255 bytes are refused on Capabilities as on Emit, and nothing is made.
func TestCapabilitiesAndEmitRefuseTheSameCallers(t *testing.T) {
	js, _, _ := server(t, "")
	for _, tc := range []struct {
		what, name    string
		ok            bool
		code          connect.Code
		reason, field string
	}{
		{"unknown", "someone", false, connect.CodePermissionDenied, "caller", ""},
		{"empty", "", true, connect.CodePermissionDenied, "caller", ""},
		{"long", strings.Repeat("a", nats.EmitterMax+1), true, connect.CodeInvalidArgument, "bound", "emitter"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			opts := natsOpts(js)
			opts.Emitter = ""
			opts.Identify = func(context.Context) (string, bool) { return tc.name, tc.ok }
			c, _ := mount(t, opts)
			_, err := capabilities(c)
			wantRefusal(t, err, tc.code, tc.reason, tc.field)
			_, err = c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg("a")}))
			wantRefusal(t, err, tc.code, tc.reason, tc.field)
			noStream(t, js)
		})
	}
}

func TestAReceiveOnlyDriverRefusesCapabilities(t *testing.T) {
	js, _, _ := server(t, "")
	c, _ := mount(t, receiveOpts(js))
	_, err := capabilities(c)
	wantRefusal(t, err, connect.CodeUnimplemented, "unsupported", "")
}
