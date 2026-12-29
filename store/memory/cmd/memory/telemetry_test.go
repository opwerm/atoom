package main

import (
	"context"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/otel/oteltest"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-store-memory", Procedure: "atoom.store.v1alpha1.ItemService/Get", Canary: canary,
		Start: func(_ *testing.T, dir string) oteltest.Run {
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args:    []string{"serve", "--socket", socket},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					_, err := storev1alpha1connect.NewItemServiceClient(client, oteltest.URL, call.ClientOptions()...).Get(ctx,
						connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte(canary)}))
					if connect.CodeOf(err) == connect.CodeNotFound {
						return nil
					}
					return err
				},
			}
		},
	})
}
