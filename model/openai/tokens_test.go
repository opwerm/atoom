package openai_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/model/modeltest"
)

func tokens(t *testing.T, o func() (uint64, error)) (uint64, string) {
	t.Helper()
	n, err := o()
	return n, reasonOf(err)
}

// The count is asked of /tokenize at the root, also behind a prefix, with the marks of the model.
func TestTokens(t *testing.T) {
	for name, prefix := range map[string]string{"root": "", "a prefix": "/llama/v1"} {
		t.Run(name, func(t *testing.T) {
			var path, body string
			s, url := stand(t, func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path = r.URL.Path
					b, _ := io.ReadAll(r.Body)
					body = string(b)
					r.URL.Path = strings.TrimPrefix(r.URL.Path, "/llama")
					r.Body = io.NopCloser(bytes.NewReader(b))
					h.ServeHTTP(w, r)
				})
			})
			e := embedder(t, options(url+prefix), 0)
			n, err := e.Tokens(t.Context(), "one two three")
			if err != nil || n != 5 {
				t.Errorf("%d, %v", n, err)
			}
			want := strings.TrimSuffix(prefix, "/v1") + "/tokenize"
			if path != want || body != `{"content":"one two three","add_special":true}` || s.Count() != 1 {
				t.Errorf("%q %q, want %q", path, body, want)
			}
		})
	}
}

func TestTokensFailures(t *testing.T) {
	for behaviour, want := range map[modeltest.Behaviour]string{
		modeltest.NoModel: model.ReasonDenied, modeltest.NotSupported: model.ReasonDenied, modeltest.NoKey: model.ReasonDenied,
		modeltest.Loading: model.ReasonEngine, modeltest.BadGateway: model.ReasonEngine, modeltest.Broken: model.ReasonKilled,
		modeltest.Dies: model.ReasonKilled, modeltest.BrokenOff: model.ReasonKilled, modeltest.Garbage: model.ReasonKilled,
		modeltest.Redirect: model.ReasonKilled, modeltest.NoValue: model.ReasonKilled, modeltest.Busy: model.ReasonQuota,
		modeltest.TooLarge: model.ReasonBound, modeltest.Rejected: model.ReasonKilled,
	} {
		t.Run(string(behaviour), func(t *testing.T) {
			var logs bytes.Buffer
			s, url := stand(t, nil)
			o := options(url)
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			const secret = "s3cret-mark"
			_, err := embedder(t, o, 0).Tokens(t.Context(), secret+" "+modeltest.Mark(behaviour, ""))
			if got := reasonOf(err); got != want {
				t.Errorf("%q, want %q (%v)", got, want, err)
			}
			a, ok := model.AttemptOf(err)
			if !ok || a.Usage.InputTokens == nil || *a.Usage.InputTokens != 0 {
				t.Errorf("an attempt with no tokens: %v %+v", ok, a)
			}
			if s.Redirected() != 0 {
				t.Error("a redirect was followed")
			}
			for _, w := range []string{secret, "standin", "refused:"} {
				if strings.Contains(logs.String(), w) || strings.Contains(err.Error(), w) {
					t.Errorf("%q is in the log or the error:\n%s\n%v", w, logs.String(), err)
				}
			}
			if strings.Count(logs.String(), "\n") != 1 {
				t.Errorf("want one line:\n%s", logs.String())
			}
			cannot := behaviour == modeltest.NoModel || behaviour == modeltest.NotSupported
			if strings.Contains(logs.String(), "cannot count tokens") != cannot {
				t.Errorf("the line:\n%s", logs.String())
			}
		})
	}
}

// An answer is read only as far as the text can give tokens.
func TestTokensAnswerIsBounded(t *testing.T) {
	_, url := stand(t, nil)
	e := embedder(t, options(url), 0)
	_, err := e.Tokens(t.Context(), modeltest.Mark(modeltest.Oversized, "1000000"))
	if got := reasonOf(err); got != model.ReasonKilled {
		t.Errorf("%q: %v", got, err)
	}
	// Under the bound the padding does no harm.
	if _, err := e.Tokens(t.Context(), modeltest.Mark(modeltest.Oversized, "1000")); err != nil {
		t.Error(err)
	}
}

// The count is of the elements, and an answer that is no array of numbers is none.
func TestTokensAnswerForm(t *testing.T) {
	for body, want := range map[string]struct {
		n      uint64
		reason string
	}{
		`{"tokens":[0,5,2]}`: {3, ""}, `{"tokens":[]}`: {0, ""}, `{"tokens":null}`: {0, model.ReasonKilled},
		`{"tokens":[[1],2]}`: {0, model.ReasonKilled}, `{"tokens":7}`: {0, model.ReasonKilled}, `{}`: {0, model.ReasonKilled},
		`{"tokens":[1,2`: {0, model.ReasonKilled},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
		e := embedder(t, options(srv.URL), 0)
		n, reason := tokens(t, func() (uint64, error) { return e.Tokens(t.Context(), "a text") })
		if n != want.n || reason != want.reason {
			t.Errorf("%s: %d %q, want %d %q", body, n, reason, want.n, want.reason)
		}
		srv.Close()
	}
}

// Nothing reaches the server: it is away (engine, no attempt), or the token file is gone (denied).
func TestTokensNotSent(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String()
	_ = l.Close()
	_, err = embedder(t, options(url), 0).Tokens(t.Context(), "a text")
	if _, ok := model.AttemptOf(err); reasonOf(err) != model.ReasonEngine || ok {
		t.Errorf("away: %v", err)
	}

	file := t.TempDir() + "/token"
	if err := os.WriteFile(file, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, url := stand(t, nil)
	o := options(url)
	o.TokenFile = file
	e := embedder(t, o, 0)
	if _, err := e.Tokens(t.Context(), "a text"); err != nil || s.Since(0)[0].Authorization != "Bearer abc" {
		t.Errorf("%v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tokens(t.Context(), "a text"); reasonOf(err) != model.ReasonDenied || s.Count() != 1 {
		t.Errorf("no token file: %v", err)
	}
}

// The deadline over a sent request is slow; before anything was sent the server cannot work now.
func TestTokensDeadline(t *testing.T) {
	_, url := stand(t, nil)
	e := embedder(t, options(url), 0)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := e.Tokens(ctx, modeltest.Mark(modeltest.Stall, "")); reasonOf(err) != model.ReasonSlow {
		t.Errorf("a stalled count: %v", err)
	}
	if _, err := e.Tokens(ctx, "a text"); reasonOf(err) != model.ReasonEngine {
		t.Errorf("after the deadline: %v", err)
	}
}

func TestTokensRetryAfter(t *testing.T) {
	_, url := stand(t, nil)
	_, err := embedder(t, options(url), 0).Tokens(t.Context(), modeltest.Mark(modeltest.BusyRetry, ""))
	if a, ok := model.AttemptOf(err); !ok || a.RetryAfter != modeltest.RetryAfterSeconds*time.Second {
		t.Errorf("%v %+v", err, a)
	}
}

// A text that cannot be sent as it is: encoding/json would change bytes that are not UTF-8, and another text would be counted.
func TestTokensOfATextThatIsNotSent(t *testing.T) {
	s, url := stand(t, nil)
	e := embedder(t, options(url), 0)
	for _, text := range []string{"", "bad \xff"} {
		if _, err := e.Tokens(t.Context(), text); reasonOf(err) != model.ReasonKilled || s.Count() != 0 {
			t.Errorf("%q: %v, %d requests", text, err, s.Count())
		}
	}
}

// A caller that gives up is named in the log, as for the other calls.
func TestTokensCancelled(t *testing.T) {
	var logs bytes.Buffer
	s, url := stand(t, nil)
	o := options(url)
	o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	e := embedder(t, o, 0)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for s.Count() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if _, err := e.Tokens(ctx, modeltest.Mark(modeltest.Stall, "")); err == nil {
		t.Fatal("counted")
	}
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "outcome=cancelled") {
		t.Errorf("%s", got)
	}
}
