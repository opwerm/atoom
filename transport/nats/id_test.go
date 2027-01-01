package nats_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
)

// An id that the header would change is refused before anything is published: `x` and `x ` were one message to JetStream, both
// answered and one of them lost.
func TestAnIDTheHeaderCannotCarryIsRefused(t *testing.T) {
	for _, tc := range []struct{ what, id string }{
		{"blank", " "},
		{"space first", " x"},
		{"space last", "x "},
		{"tab first", "\tx"},
		{"line feed last", "x\n"},
		{"line feed inside", "a\nb"},
		{"carriage return inside", "a\rb"},
		{"tab inside", "a\tb"},
		{"nul", "a\x00b"},
		{"delete", "a\x7fb"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			js, _, _ := server(t, "")
			c, _ := mount(t, natsOpts(js))
			_, err := c.Emit(context.Background(), connect.NewRequest(&transportv1alpha1.EmitRequest{Message: msg(tc.id)}))
			if err == nil {
				t.Fatal("accepted")
			}
			wantRefusal(t, err, connect.CodeInvalidArgument, "schema", "message.id")
			noStream(t, js)
		})
	}
}

// Ids that differ and that the header carries stay two messages, each delivered under its own id.
func TestIDsTheHeaderCarriesStayApart(t *testing.T) {
	js, _, _ := server(t, "")
	c, _ := mount(t, natsOpts(js))
	ids := []string{"x", "x y", "x  y", "\u00a0x", "x\u00a0", "ünïcode"}
	for _, id := range ids {
		emit(t, c, msg(id))
	}
	for i, d := range receive(t, c).take(t, len(ids)) {
		if got := d.GetMessage().GetId(); got != ids[i] {
			t.Errorf("delivery %d: id %q, want %q", i, got, ids[i])
		}
	}
}
