package sqs_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/gen/atoom/transport/v1alpha1/transportv1alpha1connect"
	"atoom.id/transport/sqs"
	"atoom.id/transport/sqs/internal/sqsfake"
)

func capabilities(c transportv1alpha1connect.TransportServiceClient) (*transportv1alpha1.CapabilitiesResponse, error) {
	resp, err := c.Capabilities(context.Background(), connect.NewRequest(&transportv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// noCalls fails the test when the driver called the queue.
func noCalls(t *testing.T, f *sqsfake.Fake) {
	t.Helper()
	for _, op := range []string{"SendMessage", "ReceiveMessage", "DeleteMessageBatch"} {
		if n := f.Calls(op); n != 0 {
			t.Fatalf("%d calls of %s", n, op)
		}
	}
}

func TestCapabilitiesSaysTheEmitterAndTheBoundAndCallsNothing(t *testing.T) {
	f := sqsfake.New()
	c, _ := mount(t, fakeOpts(f))
	got, err := capabilities(c)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetEmitter() != "test@host" || got.GetMaxMessageBytes() != sqs.MessageMax {
		t.Fatalf("%v", got)
	}
	noCalls(t, f)
	// The name said is the name delivered.
	emit(t, c, msg("a"))
	if d := receive(t, c).take(t, 1)[0]; d.GetEmitter() != got.GetEmitter() {
		t.Fatalf("delivered as %q, said %q", d.GetEmitter(), got.GetEmitter())
	}

	opts := fakeOpts(f)
	opts.MessageMax = 100
	small, _ := mount(t, opts)
	if got, err := capabilities(small); err != nil || got.GetMaxMessageBytes() != 100 {
		t.Fatalf("%v %v", got, err)
	}
}

// A name the host cannot give, an empty one and one over 255 bytes are refused on Capabilities as on Emit, and nothing is sent.
func TestCapabilitiesAndEmitRefuseTheSameCallers(t *testing.T) {
	for _, tc := range []struct {
		what, name    string
		ok            bool
		code          connect.Code
		reason, field string
	}{
		{"unknown", "someone", false, connect.CodePermissionDenied, "caller", ""},
		{"empty", "", true, connect.CodePermissionDenied, "caller", ""},
		{"long", strings.Repeat("a", sqs.EmitterMax+1), true, connect.CodeInvalidArgument, "bound", "emitter"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			f := sqsfake.New()
			opts := fakeOpts(f)
			opts.Emitter = ""
			opts.Identify = func(context.Context) (string, bool) { return tc.name, tc.ok }
			c, _ := mount(t, opts)
			_, err := capabilities(c)
			wantRefusal(t, err, tc.code, tc.reason, tc.field)
			_, err = c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg("a")}))
			wantRefusal(t, err, tc.code, tc.reason, tc.field)
			noCalls(t, f)
		})
	}
}
