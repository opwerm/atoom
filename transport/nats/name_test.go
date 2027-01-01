package nats_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
)

// A name that the header would change, or that a delivery cannot hold, is refused by Capabilities and by Emit alike, before anything is
// published: the driver carries a name unchanged or refuses the call.
func TestANameTheHeaderCannotCarryIsRefused(t *testing.T) {
	for _, tc := range []struct{ what, name string }{
		{"blank", " "},
		{"space first", " svc"},
		{"space last", "svc "},
		{"tab first", "\tsvc"},
		{"line feed last", "svc\n"},
		{"line feed inside", "a\nb"},
		{"carriage return inside", "a\rb"},
		{"tab inside", "a\tb"},
		{"nul", "a\x00b"},
		{"delete", "a\x7fb"},
		{"not UTF-8", "a\xffb"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			js, _, _ := server(t, "")
			opts := natsOpts(js)
			opts.Emitter = tc.name
			c, _ := mount(t, opts)
			got, capErr := capabilities(c)
			_, emitErr := c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg("a")}))
			if capErr == nil || emitErr == nil {
				t.Logf("Capabilities: %q, %v; Emit: %v", got.GetEmitter(), capErr, emitErr)
			}
			if emitErr == nil {
				// What the consumer gets of an accepted message, if it gets it.
				d := receive(t, c).take(t, 1)[0]
				t.Fatalf("accepted; delivered as %q", d.GetEmitter())
			}
			wantRefusal(t, capErr, connect.CodeInvalidArgument, "schema", "emitter")
			wantRefusal(t, emitErr, connect.CodeInvalidArgument, "schema", "emitter")
			noStream(t, js)
		})
	}
}

// Spaces inside a name, letters outside ASCII and a no-break space at an end are carried unchanged, so they are accepted.
func TestANameTheHeaderCarriesIsDeliveredUnchanged(t *testing.T) {
	for _, name := range []string{"a b", "ünïcode@host", "\u00a0svc\u00a0", "a:b"} {
		t.Run(name, func(t *testing.T) {
			js, _, _ := server(t, "")
			opts := natsOpts(js)
			opts.Emitter = name
			c, _ := mount(t, opts)
			got, err := capabilities(c)
			if err != nil || got.GetEmitter() != name {
				t.Fatalf("%q %v", got.GetEmitter(), err)
			}
			emit(t, c, msg("a"))
			if d := receive(t, c).take(t, 1)[0]; d.GetEmitter() != name {
				t.Fatalf("delivered as %q, want %q", d.GetEmitter(), name)
			}
		})
	}
}
