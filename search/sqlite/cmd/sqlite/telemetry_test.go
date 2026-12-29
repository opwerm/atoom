package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/otel/oteltest"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-search-sqlite", Procedure: "atoom.search.v1alpha1.SearchWriteService/GetCursor", Canary: canary,
		Start: func(t *testing.T, dir string) oteltest.Run {
			declaration := filepath.Join(dir, "d.json")
			if err := os.WriteFile(declaration, []byte(`{"languages": ["en"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			write, read := filepath.Join(dir, "w"), filepath.Join(dir, "r")
			return oteltest.Run{
				Args: []string{"serve", "--db", filepath.Join(dir, "db"), "--declaration", declaration, "--socket", write,
					"--read-socket", read},
				Sockets: []string{write, read},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(write)
					defer client.CloseIdleConnections()
					_, err := searchv1alpha1connect.NewSearchWriteServiceClient(client, oteltest.URL, call.ClientOptions()...).GetCursor(ctx,
						connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: canary}))
					return err
				},
			}
		},
	})
}
