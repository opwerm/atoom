package sqs_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/sqs"
	"atoom.id/transport/sqs/internal/sqsfake"
)

// A name that a message attribute of SQS does not hold, or would change, is refused by Capabilities and by Emit alike, before anything is
// sent: the driver carries a name unchanged or refuses the call. A fixed one does not make a driver at all.
func TestANameAnAttributeCannotCarryIsRefused(t *testing.T) {
	for _, tc := range []struct{ what, name string }{
		{"nul", "a\x00b"},
		{"control", "a\x01b"},
		{"not a character", "a\ufffeb"},
		{"not UTF-8", "a\xffb"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			f := sqsfake.New()
			opts := fakeOpts(f)
			opts.Emitter = tc.name
			if _, err := sqs.New(opts); !errors.Is(err, sqs.ErrOptions) || !strings.Contains(err.Error(), "Options.Emitter") ||
				strings.Contains(err.Error(), tc.name) {
				t.Errorf("New with the name as Emitter: %v", err)
			}
			// Identify overrides Emitter, which is then not looked at.
			opts.Identify = func(context.Context) (string, bool) { return tc.name, true }
			c, _ := mount(t, opts)
			_, capErr := capabilities(c)
			_, emitErr := c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg("a")}))
			if capErr == nil || emitErr == nil {
				t.Fatalf("Capabilities: %v; Emit: %v", capErr, emitErr)
			}
			wantRefusal(t, capErr, connect.CodeInvalidArgument, "schema", "emitter")
			wantRefusal(t, emitErr, connect.CodeInvalidArgument, "schema", "emitter")
			noCalls(t, f)
		})
	}
}

// White space, line ends and DEL are characters an attribute holds, so such a name is accepted and delivered unchanged.
func TestANameAnAttributeCarriesIsDeliveredUnchanged(t *testing.T) {
	for _, name := range []string{" svc ", "a\tb", "a\r\nb", "a\x7fb", "ünïcode@host", " "} {
		f := sqsfake.New()
		opts := fakeOpts(f)
		opts.Emitter = name
		c, _ := mount(t, opts)
		got, err := capabilities(c)
		if err != nil || got.GetEmitter() != name {
			t.Fatalf("%q: %q %v", name, got.GetEmitter(), err)
		}
		emit(t, c, msg("a"))
		if d := receive(t, c).take(t, 1)[0]; d.GetEmitter() != name {
			t.Fatalf("delivered as %q, want %q", d.GetEmitter(), name)
		}
	}
}
