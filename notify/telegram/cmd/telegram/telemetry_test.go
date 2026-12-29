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
	"atoom.id/telegram/bot/bottest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const doc = `{"notify": {"templates": {"backup-failed": {"urgency": "urgent", "callers": ["uid:UID"], "text": {"en": "Backup failed\nLook."}}},
		"destinations": {"ops": {"to": ["-1000000000001"], "callers": ["uid:UID"]}}},
		"telegram": {"tokenFile": "TOKEN", "url": "URL"}}`
	stand := bottest.New()
	t.Cleanup(stand.Close)
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-notify-telegram", Procedure: "atoom.notify.v1alpha1.NotifyService/Capabilities", Line: "notify: starting",
		// The token of the bot.
		Canary: bottest.Token,
		Start: func(t *testing.T, dir string) oteltest.Run {
			token, err := bottest.TokenFile(dir, bottest.Token)
			if err != nil {
				t.Fatal(err)
			}
			config, socket := filepath.Join(dir, "c.json"), filepath.Join(dir, "s")
			filled := strings.NewReplacer("UID", strconv.Itoa(os.Getuid()), "TOKEN", token, "URL", stand.URL).Replace(doc)
			if err := os.WriteFile(config, []byte(filled), 0o600); err != nil {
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
