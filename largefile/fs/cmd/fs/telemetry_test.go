package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	"atoom.id/otel/oteltest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-largefile-fs", Procedure: "atoom.largefile.v1alpha1.LargeFileService/Stat", Canary: canary,
		Start: func(t *testing.T, dir string) oteltest.Run {
			socket, root := filepath.Join(dir, "s"), filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			return oteltest.Run{
				Args:    []string{"serve", "--socket", socket, "--root", root},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					_, err := largefilev1alpha1connect.NewLargeFileServiceClient(client, oteltest.URL, call.ClientOptions()...).Stat(ctx,
						connect.NewRequest(&largefilev1alpha1.StatRequest{Path: canary}))
					if connect.CodeOf(err) == connect.CodeNotFound {
						return nil
					}
					return err
				},
			}
		},
	})
}
