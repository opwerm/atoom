package openai_test

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

func TestWhoseFaultATranscriptionThatFailed(t *testing.T) {
	hijacked := func(w http.ResponseWriter) {
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = c.Close()
		}
	}
	for name, c := range map[string]struct {
		status int // 0 closes the connection with no answer
		body   string
		reason string
	}{
		"bad gateway":     {502, "", "engine"},
		"loading":         {503, "", "engine"},
		"gateway timeout": {504, "", "engine"},
		"server error":    {500, "", "killed"},
		"bad request":     {400, "", "killed"},
		"unknown status":  {418, "", "killed"},
		"no answer":       {200, "<html>", "killed"},
		"dies":            {0, "", "killed"},
		"broken off":      {200, "{", "killed"}, // shorter than the length it promises
		"over the limit":  {200, strings.Repeat(" ", 64<<20+1), "killed"},
	} {
		t.Run(name, func(t *testing.T) {
			s := speechServer(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if c.status == 0 {
					hijacked(w)
					return
				}
				if name == "broken off" {
					w.Header().Set("Content-Length", "1000")
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			})
			_, err := transcribe(t, s)
			if _, got := model.Classify(err); got != c.reason {
				t.Errorf("%v, want %s", err, c.reason)
			}
		})
	}
}

// Nothing leaves: a token file that is gone needs a person, and a wall time that passed while waiting is not the recording's.
func TestATranscriptionThatWasNeverSent(t *testing.T) {
	file := tokenFile(t)
	for name, c := range map[string]struct {
		set    func(*openai.Options)
		after  func() // runs once the client is made
		reason string
	}{
		"the token file is gone": {func(o *openai.Options) { o.TokenFile = file }, func() { _ = os.Remove(file) }, "denied"},
		"the wall time is over": {func(o *openai.Options) {
			o.Token = func(ctx context.Context) (string, error) { <-ctx.Done(); return "t", nil }
		}, func() {}, "engine"},
	} {
		t.Run(name, func(t *testing.T) {
			url, n := server(t, func(http.ResponseWriter, *http.Request) {})
			o := options(url)
			c.set(&o)
			s, err := openai.NewSpeech(o)
			if err != nil {
				t.Fatal(err)
			}
			c.after()
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			h, err := s.Transcribe(ctx, openai.Audio{Data: []byte("sound"), Name: "audio.wav"})
			if _, got := model.Classify(err); got != c.reason || h.Sent || n.Load() != 0 {
				t.Errorf("%v, sent %v, want %s", err, h.Sent, c.reason)
			}
		})
	}
}

// A server that is not there was not reached: engine.
func TestATranscriptionServerThatIsAway(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	address := srv.URL
	srv.Close()
	s, err := openai.NewSpeech(openai.Options{
		Address: address, Model: "m", EngineVersion: "1", Service: "local", Reach: model.ReachMachine,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := transcribe(t, s)
	if _, got := model.Classify(err); got != "engine" || h.Sent {
		t.Errorf("%v, sent %v", err, h.Sent)
	}
}
