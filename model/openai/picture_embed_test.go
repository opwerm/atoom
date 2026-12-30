package openai_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

func pictureEmbedder(t *testing.T, o openai.Options) *openai.PictureEmbedder {
	t.Helper()
	e, err := openai.NewPictureEmbedder(o, modeltest.Dimensions)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func see(t *testing.T, e *openai.PictureEmbedder, picture string) (openai.Embedded, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return e.Embed(ctx, []byte(picture))
}

func pictureOptions(address string, logs io.Writer) openai.Options {
	return openai.Options{
		Address: address, Model: "m", EngineVersion: "1", Service: "test", Reach: model.ReachMachine,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	}
}

// The server is asked for its marker once, and again only after a failure; a server started again is found and asked once more.
func TestAPictureAndTheMarker(t *testing.T) {
	s, url := stand(t, nil)
	e := pictureEmbedder(t, pictureOptions(url+"/v1", io.Discard))
	if s.Asked() != 0 || s.Count() != 0 {
		t.Fatal("New asked the server")
	}
	for range 2 {
		got, err := see(t, e, "a picture")
		if err != nil {
			t.Fatal(err)
		}
		if !near(got.Items[0].Vector, modeltest.Vector("a picture")) || got.Restarted || got.Requests != 1 {
			t.Errorf("%+v", got)
		}
		// The server counts nothing.
		if got.Usage.InputTokens != nil || got.Usage.OutputTokens != nil {
			t.Errorf("usage %+v", got.Usage)
		}
	}
	if s.Asked() != 1 {
		t.Errorf("/props read %d times", s.Asked())
	}
	s.Restart()
	got, err := see(t, e, "a picture")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Restarted || got.Requests != 2 || s.Asked() != 2 || got.Items[0].Vector == nil {
		t.Errorf("%+v, /props read %d times", got, s.Asked())
	}
}

// Behind a server that starts and stops models, each has a path of its own, and both addresses stay under it.
func TestAPictureBehindAPrefix(t *testing.T) {
	const prefix = "/upstream/pictures"
	var paths []string
	_, url := stand(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			r.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
			h.ServeHTTP(w, r)
		})
	})
	if _, err := see(t, pictureEmbedder(t, pictureOptions(url+prefix, io.Discard)), "a picture"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths, ", "); got != "GET "+prefix+"/props, POST "+prefix+"/embeddings" {
		t.Error(got)
	}
}

// A server with no picture file is denied, never killed, also when it was started again without one.
func TestNoVision(t *testing.T) {
	s, url := stand(t, nil)
	s.NoVision = true
	e := pictureEmbedder(t, pictureOptions(url, io.Discard))
	got, err := see(t, e, "a picture")
	if reasonOf(err) != model.ReasonDenied || got.Requests != 0 || s.Count() != 0 {
		t.Errorf("%v, %d requests", err, s.Count())
	}
	if _, ok := model.AttemptOf(err); ok {
		t.Error("an attempt, though nothing of a picture left")
	}

	s.NoVision = false
	if _, err := see(t, e, "a picture"); err != nil {
		t.Fatal(err)
	}
	s.Restart()
	s.NoVision = true
	if _, err := see(t, e, "a picture"); reasonOf(err) != model.ReasonDenied {
		t.Errorf("%v", err)
	}
}

// A picture that fails is blamed only when the server still gives the vector of a text.
func TestAFailedPicture(t *testing.T) {
	s, url := stand(t, nil)
	var logs bytes.Buffer
	e := pictureEmbedder(t, pictureOptions(url, &logs))
	picture := "s3cret-picture " + modeltest.Mark(modeltest.Broken, "")
	got, err := see(t, e, picture)
	if err != nil {
		t.Fatal(err)
	}
	if got.Items[0].Refused != model.ReasonKilled || got.Requests != 2 {
		t.Errorf("%+v", got)
	}
	if last := s.Since(s.Count() - 1)[0]; last.Parts[0].Text != "a" {
		t.Errorf("the last request is %q", last.Parts[0].Text)
	}
	if strings.Contains(logs.String(), "s3cret") || strings.Contains(logs.String(), "refused: ") {
		t.Errorf("the log holds the picture or a message: %s", logs.String())
	}

	// A server that fails on the text too is no fault of the picture.
	_, url = stand(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/embeddings" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	if _, err := see(t, pictureEmbedder(t, pictureOptions(url, io.Discard)), "a picture"); reasonOf(err) != model.ReasonKilled {
		t.Errorf("%v", err)
	}
}

func TestPictureAnswers(t *testing.T) {
	for behaviour, want := range map[modeltest.Behaviour]struct{ call, item string }{
		modeltest.ShortVector:  {call: model.ReasonDenied},
		modeltest.WideVector:   {call: model.ReasonDenied},
		modeltest.ZeroVector:   {item: model.ReasonUnfit},
		modeltest.NullNumber:   {item: model.ReasonUnfit},
		modeltest.NoValue:      {item: model.ReasonKilled},
		modeltest.NoIndex:      {item: model.ReasonKilled},
		modeltest.MissingEntry: {item: model.ReasonKilled},
		modeltest.ExtraEntry:   {item: model.ReasonKilled},
		modeltest.Garbage:      {item: model.ReasonKilled},
		modeltest.Redirect:     {item: model.ReasonKilled},
		modeltest.TooLarge:     {item: model.ReasonBound},
		modeltest.Loading:      {call: model.ReasonEngine},
		modeltest.Busy:         {call: model.ReasonQuota},
		modeltest.NoKey:        {call: model.ReasonDenied},
		modeltest.NotSupported: {call: model.ReasonDenied},
	} {
		s, url := stand(t, nil)
		got, err := see(t, pictureEmbedder(t, pictureOptions(url, io.Discard)), modeltest.Mark(behaviour, ""))
		item := ""
		if err == nil {
			item = got.Items[0].Refused
		}
		if reasonOf(err) != want.call || item != want.item {
			t.Errorf("%s: call %v, item %q, want %+v", behaviour, err, item, want)
		}
		if s.Redirected() != 0 {
			t.Errorf("%s: a redirect was followed", behaviour)
		}
	}
}

// What /props says decides, and an answer of it is bounded.
func TestProps(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"not found": {status: http.StatusNotFound, want: model.ReasonDenied},
		"loading":   {status: http.StatusServiceUnavailable, want: model.ReasonEngine},
		"broken":    {status: http.StatusInternalServerError, want: model.ReasonEngine},
		"redirect":  {status: http.StatusTemporaryRedirect, want: model.ReasonEngine},
		"garbage":   {status: http.StatusOK, body: "<html>", want: model.ReasonEngine},
		"too large": {status: http.StatusOK, body: strings.Repeat(" ", 2<<20) + "{}", want: model.ReasonEngine},
		"nothing":   {status: http.StatusOK, body: "{}", want: model.ReasonDenied},
		"no marker": {status: http.StatusOK, body: `{"modalities":{"vision":true}}`, want: model.ReasonDenied},
		"two lines": {status: http.StatusOK, body: `{"modalities":{"vision":true},"media_marker":"a\nb"}`, want: model.ReasonDenied},
		"no vision": {status: http.StatusOK, body: `{"modalities":{"vision":false},"media_marker":"<m>"}`, want: model.ReasonDenied},
		"long one":  {status: http.StatusOK, body: `{"modalities":{"vision":true},"media_marker":"` + strings.Repeat("m", 300) + `"}`, want: model.ReasonDenied},
	} {
		posted := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/props" {
				posted++
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		_, err := see(t, pictureEmbedder(t, pictureOptions(srv.URL, io.Discard)), "a picture")
		srv.Close()
		if reasonOf(err) != tc.want || posted != 0 {
			t.Errorf("%s: %v, %d posts, want %s", name, err, posted, tc.want)
		}
	}
}
