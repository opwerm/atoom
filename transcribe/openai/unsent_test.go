package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"atoom.id/transcribe"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// The server refuses the recording and the sample never leaves: the attempt says nothing of a sample.
func TestASampleThatWasNotSentIsNotToldOf(t *testing.T) {
	for _, cause := range []string{"a refused connection", "a token that cannot be read"} {
		t.Run(cause, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
				t.Fatal(err)
			}
			var srv *httptest.Server
			srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if cause == "a refused connection" {
					_ = srv.Listener.Close()
				} else {
					_ = os.Remove(token)
				}
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusBadRequest)
			}))
			srv.Start()
			t.Cleanup(srv.Close)
			o := options(t, &speechtest.Server{}, &logged{})
			o.Client.Address, o.Client.TokenFile = srv.URL, token
			_, err := send(t, serve(t, o), "audio/wav", speechtest.File("audio/wav", "x"))
			_, reason := transcribe.Classify(err)
			a, sent := transcribe.AttemptOf(err)
			if reason != transcribe.ReasonEngine || !sent || a.SampleRead != nil {
				t.Errorf("%v, attempt %v", err, a)
			}
		})
	}
}
