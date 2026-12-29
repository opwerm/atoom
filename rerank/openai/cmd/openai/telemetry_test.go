package main

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/model/modeltest"
	"atoom.id/otel/oteltest"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
	"atoom.id/rerank/gen/atoom/rerank/v1alpha1/rerankv1alpha1connect"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	stand := httptest.NewServer(modeltest.New())
	t.Cleanup(stand.Close)
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-rerank-openai", Procedure: "atoom.rerank.v1alpha1.RerankService/Rerank", Line: "model: a re-ranking",
		Canary: canary,
		Start: func(_ *testing.T, dir string) oteltest.Run {
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args: []string{"serve", "--socket", socket, "--address", stand.URL, "--model", "stand-model", "--engine-version", "1",
					"--service", "local", "--reach", "machine"},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					_, err := rerankv1alpha1connect.NewRerankServiceClient(client, oteltest.URL).Rerank(ctx,
						connect.NewRequest(&rerankv1alpha1.RerankRequest{
							Question: canary, Candidates: []string{canary}, AllowedReach: rerankv1alpha1.Reach_REACH_MACHINE,
						}))
					return err
				},
			}
		},
	})
}
