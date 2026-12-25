package openai_test

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/openai"
)

// speechServer makes a client of a server that answers as serve does.
func speechServer(t *testing.T, serve http.HandlerFunc) *openai.Speech {
	t.Helper()
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	o := openai.Options{
		Address: srv.URL, Model: "m", EngineVersion: "1", Service: "local", Reach: model.ReachMachine,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	s, err := openai.NewSpeech(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func transcribe(t *testing.T, s *openai.Speech) (openai.Heard, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	return s.Transcribe(ctx, openai.Audio{Data: []byte("sound"), Name: "audio.wav", Language: "nl"})
}

func TestTheRequestOfATranscription(t *testing.T) {
	got := map[string]string{}
	s := speechServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err == nil {
			for k, v := range r.MultipartForm.Value {
				got[k] = v[0]
			}
		}
		_, _ = io.WriteString(w, `{"segments":[]}`)
	})
	if _, err := transcribe(t, s); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"model": "m", "response_format": "verbose_json", "temperature": "0", "token_timestamps": "false", "no_language_probabilities": "true", "language": "nl"}
	if !maps.Equal(got, want) {
		t.Errorf("fields %v, want %v", got, want)
	}
}
