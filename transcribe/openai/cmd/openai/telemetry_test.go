package main

import (
	"context"
	"encoding/binary"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"atoom.id/otel/oteltest"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// recording is a WAV file of a quarter of a second of silence: 16-bit mono at 16 kHz.
func recording() []byte {
	const rate, data = 16000, 8000
	b := []byte("RIFF")
	b = binary.LittleEndian.AppendUint32(b, 36+data)
	b = append(b, "WAVEfmt "...)
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1) // PCM
	b = binary.LittleEndian.AppendUint16(b, 1) // mono
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, 2*rate)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, data)
	return append(b, make([]byte, data)...)
}

func TestTheTelemetryOfTheProgram(t *testing.T) {
	stand := httptest.NewServer(&speechtest.Server{})
	t.Cleanup(stand.Close)
	file := recording()
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-transcribe-openai", Procedure: "atoom.transcribe.v1alpha1.TranscribeService/Transcribe",
		Line: "model: a transcription",
		Start: func(_ *testing.T, dir string) oteltest.Run {
			socket := filepath.Join(dir, "s")
			return oteltest.Run{
				Args: []string{"serve", "--socket", socket, "--address", stand.URL, "--model", "stand-in", "--engine-version", "1",
					"--service", "local", "--reach", "machine"},
				Sockets: []string{socket},
				Call: func(ctx context.Context) error {
					client := oteltest.Client(socket)
					defer client.CloseIdleConnections()
					stream := transcribev1alpha1connect.NewTranscribeServiceClient(client, oteltest.URL).Transcribe(ctx)
					for _, m := range []*transcribev1alpha1.TranscribeRequest{
						{Content: &transcribev1alpha1.TranscribeRequest_Source{Source: &transcribev1alpha1.Source{
							Size: uint64(len(file)), MediaType: "audio/wav", AllowedReach: transcribev1alpha1.Reach_REACH_MACHINE,
						}}},
						{Content: &transcribev1alpha1.TranscribeRequest_Chunk{Chunk: file}},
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
