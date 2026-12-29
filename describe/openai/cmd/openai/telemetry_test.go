package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http/httptest"
	"path/filepath"
	"testing"

	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/model/modeltest"
	"atoom.id/otel/oteltest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	stand := httptest.NewServer(modeltest.New())
	t.Cleanup(stand.Close)
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-describe-openai", Procedure: "atoom.describe.v1alpha1.DescribeService/Describe", Line: "model: a call",
		Start: func(_ *testing.T, dir string) oteltest.Run {
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args: []string{"serve", "--socket", socket, "--address", stand.URL, "--model", "stand-model", "--engine-version", "1",
					"--service", "local", "--reach", "machine"},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					stream := describev1alpha1connect.NewDescribeServiceClient(client, oteltest.URL).Describe(ctx)
					for _, m := range []*describev1alpha1.DescribeRequest{
						{Content: &describev1alpha1.DescribeRequest_Source{Source: &describev1alpha1.Source{
							Size: uint64(picture.Len()), MediaType: "image/png", AllowedReach: describev1alpha1.Reach_REACH_MACHINE, //nolint:gosec // small
						}}},
						{Content: &describev1alpha1.DescribeRequest_Chunk{Chunk: picture.Bytes()}},
					} {
						if err := stream.Send(m); err != nil {
							return err
						}
					}
					_, err := stream.CloseAndReceive()
					return err
				},
			}
		},
	})
}
