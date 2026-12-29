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
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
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
		Service: "atoom-store-postgres", Procedure: "atoom.store.v1alpha1.ItemService/Get", Line: "postgres item driver starting",
		Canary: canary,
		Start: func(_ *testing.T, dir string) oteltest.Run {
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args:    []string{"serve", "--socket", socket, "--dsn", dsn, "--schema", "telemetry_" + strconv.Itoa(os.Getpid())},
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
