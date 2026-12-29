package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/otel/oteltest"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
)

// The test needs the throwaway server that ATOOM_POSTGRES_DSN names, as the driver's own tests do.
func TestTheTelemetryOfTheProgram(t *testing.T) {
	dsn := os.Getenv("ATOOM_POSTGRES_DSN")
	if dsn == "" {
		if os.Getenv("ATOOM_REQUIRE_POSTGRES") != "" {
			t.Fatal("ATOOM_POSTGRES_DSN is not set and the run is required to use PostgreSQL")
		}
		t.Skip("no ATOOM_POSTGRES_DSN")
	}
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-search-postgres", Procedure: "atoom.search.v1alpha1.SearchWriteService/GetCursor", Canary: canary,
		Start: func(t *testing.T, dir string) oteltest.Run {
			declaration := filepath.Join(dir, "d.json")
			if err := os.WriteFile(declaration, []byte(`{"languages": ["en"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			write, read := filepath.Join(dir, "w"), filepath.Join(dir, "r")
			return oteltest.Run{
				Args: []string{"serve", "--dsn", dsn, "--schema", "telemetry_" + strconv.Itoa(os.Getpid()), "--declaration", declaration,
					"--socket", write, "--read-socket", read},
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
