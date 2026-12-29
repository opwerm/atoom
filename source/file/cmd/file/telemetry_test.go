package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/otel/oteltest"
	sourcev1alpha1 "atoom.id/source/gen/atoom/source/v1alpha1"
	"atoom.id/source/gen/atoom/source/v1alpha1/sourcev1alpha1connect"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-source-file", Procedure: "atoom.source.v1alpha1.SourceService/Read", Line: "config directory failed",
		// The driver's own log names the document it could not open; the field is not one that is sent.
		Canary: canary, CanaryLocal: true,
		Start: func(t *testing.T, dir string) oteltest.Run {
			socket, documents := filepath.Join(dir, "s"), filepath.Join(dir, "d")
			// A socket in the place of a document: it cannot be opened, and the driver logs that.
			if err := os.Mkdir(documents, 0o700); err != nil {
				t.Fatal(err)
			}
			var listen net.ListenConfig
			l, err := listen.Listen(t.Context(), "unix", filepath.Join(documents, canary+".jws"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
			return oteltest.Run{
				Args:    []string{"serve", "--socket", socket, "--dir", documents},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					_, err := sourcev1alpha1connect.NewSourceServiceClient(client, oteltest.URL, call.ClientOptions()...).Read(ctx,
						connect.NewRequest(&sourcev1alpha1.ReadRequest{Name: canary}))
					if connect.CodeOf(err) == connect.CodeUnavailable {
						return nil
					}
					return err
				},
			}
		},
	})
}
