package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"

	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
	"atoom.id/ask/gen/atoom/ask/v1alpha1/askv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/otel/oteltest"
	"atoom.id/telegram/bot/bottest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const doc = `{"ask": {"templates": {"deploy": {"callers": ["uid:UID"], "answers": [{"name": "yes", "text": {"en": "Deploy"}},
		{"name": "no", "text": {"en": "Do not"}}], "text": {"en": "Deploy?"}}},
		"destinations": {"release": {"to": ["-1000000000001"], "people": ["424242"], "callers": ["uid:UID"]}}},
		"telegram": {"tokenFile": "TOKEN", "url": "URL"}}`
	stand := bottest.New()
	t.Cleanup(stand.Close)
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-ask-telegram", Procedure: "atoom.ask.v1alpha1.AskService/Capabilities", Line: "ask: starting",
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
					_, err := askv1alpha1connect.NewAskServiceClient(client, oteltest.URL, call.ClientOptions()...).Capabilities(ctx,
						connect.NewRequest(&askv1alpha1.CapabilitiesRequest{}))
					return err
				},
			}
		},
	})
}
