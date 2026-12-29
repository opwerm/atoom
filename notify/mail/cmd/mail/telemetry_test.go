package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/notify/gen/atoom/notify/v1alpha1/notifyv1alpha1connect"
	"atoom.id/otel/oteltest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	// A mail server that is not there: the call asks only what the port offers.
	const doc = `{"notify": {"templates": {"backup-failed": {"urgency": "urgent", "callers": ["uid:UID"], "text": {"en": "Backup failed\nLook."}}},
		"destinations": {"ops": {"to": ["ops@example.com"], "callers": ["uid:UID"]}}},
		"mail": {"host": "127.0.0.1", "port": 1, "tls": "starttls", "from": "notices@example.com"}}`
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-notify-mail", Procedure: "atoom.notify.v1alpha1.NotifyService/Capabilities",
		Start: func(t *testing.T, dir string) oteltest.Run {
			config, socket := filepath.Join(dir, "c.json"), filepath.Join(dir, "s")
			if err := os.WriteFile(config, []byte(strings.ReplaceAll(doc, "UID", strconv.Itoa(os.Getuid()))), 0o600); err != nil {
				t.Fatal(err)
			}
			return oteltest.Run{
				Args:    []string{"serve", "--config", config, "--socket", socket},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					_, err := notifyv1alpha1connect.NewNotifyServiceClient(client, oteltest.URL, call.ClientOptions()...).Capabilities(ctx,
						connect.NewRequest(&notifyv1alpha1.CapabilitiesRequest{}))
					return err
				},
			}
		},
	})
}
