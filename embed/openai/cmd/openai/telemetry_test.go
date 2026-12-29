package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/model/modeltest"
	"atoom.id/otel/oteltest"
)

// canary stands for a text of the host: nothing of telemetry may hold it.
const canary = "canary-5d1e0a7c"

// card is a card file whose reference vector is the stand-in's, so that the stand-in passes the check of the space.
func card(t *testing.T, path string) {
	t.Helper()
	const text = "a fixed text"
	var vector []byte
	for _, v := range modeltest.Vector(text) {
		vector = binary.LittleEndian.AppendUint32(vector, math.Float32bits(v))
	}
	raw, err := json.Marshal(map[string]any{
		"name": "stand/model", "revision": "1", "pooling": "cls", "dimensions": modeltest.Dimensions, "normalising": "l2",
		"question_prefix": "q: ", "document_prefix": "d: ",
		"reference": []any{map[string]any{"name": "n", "text": text, "vector": base64.StdEncoding.EncodeToString(vector)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTheTelemetryOfTheProgram(t *testing.T) {
	stand := httptest.NewServer(modeltest.New())
	t.Cleanup(stand.Close)
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-embed-openai", Procedure: "atoom.embed.v1alpha1.EmbedService/Embed", Line: "model: an embedding", Canary: canary,
		Start: func(t *testing.T, dir string) oteltest.Run {
			socket, file := filepath.Join(dir, "s"), filepath.Join(dir, "card.json")
			card(t, file)
			return oteltest.Run{
				Args: []string{"serve", "--socket", socket, "--address", stand.URL, "--model", "stand-model", "--engine-version", "1",
					"--service", "local", "--reach", "machine", "--card-file", file},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					res, err := embedv1alpha1connect.NewEmbedServiceClient(client, oteltest.URL).Embed(ctx,
						connect.NewRequest(&embedv1alpha1.EmbedRequest{
							Texts: []string{canary}, Role: embedv1alpha1.Role_ROLE_DOCUMENT, AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
						}))
					if err == nil && len(res.Msg.GetItems()) != 1 {
						err = fmt.Errorf("%d items", len(res.Msg.GetItems()))
					}
					return err
				},
			}
		},
	})
}
