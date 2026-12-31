package main

import (
	"context"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/otel/oteltest"
	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/gen/atoom/transport/v1alpha1/transportv1alpha1connect"
	"atoom.id/transport/nats/internal/natstest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-transport-nats", Procedure: "atoom.transport.v1alpha1.TransportService/Emit", Canary: canary,
		Start: func(t *testing.T, dir string) oteltest.Run {
			url, halt, err := natstest.Start(natstest.Options{Dir: filepath.Join(dir, "js")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(halt)
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args: []string{"serve", "--socket", socket, "--url", url, "--stream", "LOG", "--subject", "log.records", "--consumer",
					"writer", "--emitter", "local", "--create"},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					_, err := transportv1alpha1connect.NewTransportServiceClient(client, oteltest.URL, call.ClientOptions()...).Emit(ctx,
						connect.NewRequest(&transportv1alpha1.EmitRequest{
							Message: &transportv1alpha1.Message{Id: "m-1", Payload: []byte(canary)}, Blocking: true}))
					return err
				},
			}
		},
	})
}
