//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"atoom.id/common/call"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/convert/pdf"
	"atoom.id/convert/pdf/internal/pdftest"
	"atoom.id/otel/oteltest"
)

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-convert-pdf", Procedure: "atoom.convert.v1alpha1.ConvertService/Convert", Line: "convert",
		Canary: canary,
		Start: func(_ *testing.T, dir string) oteltest.Run {
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args:    []string{"serve", "--socket", socket, "--scratch", dir, "--allow-memory-read-by-same-user"},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					data := pdftest.Text(canary)
					res, err := convert.Send(ctx, convertv1alpha1connect.NewConvertServiceClient(client, oteltest.URL, call.ClientOptions()...),
						&convertv1alpha1.Source{Size: uint64(len(data)), MediaType: pdf.MediaType}, bytes.NewReader(data))
					if err != nil {
						return err
					}
					// A child read the file: its environment is empty, and this process has the telemetry.
					if !strings.Contains(res.String(), canary) {
						return errors.New("the text of the file did not come back")
					}
					return nil
				},
			}
		},
	})
}
