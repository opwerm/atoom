package start_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"atoom.id/common/start"
)

func get(h http.Handler, method string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, "/", nil))
	return w
}

func TestLiveAndReady(t *testing.T) {
	away := func(context.Context) error { return errors.New(secret) }
	for name, c := range map[string]struct {
		handler http.Handler
		method  string
		status  int
	}{
		"live":                      {start.Live(), http.MethodGet, 200},
		"live, HEAD":                {start.Live(), http.MethodHead, 200},
		"live, POST":                {start.Live(), http.MethodPost, 405},
		"ready with no check":       {start.Ready(nil, quiet()), http.MethodGet, 200},
		"ready":                     {start.Ready(func(context.Context) error { return nil }, quiet()), http.MethodHead, 200},
		"not ready":                 {start.Ready(away, quiet()), http.MethodGet, 503},
		"not ready, DELETE refused": {start.Ready(away, quiet()), http.MethodDelete, 405},
	} {
		w := get(c.handler, c.method)
		if w.Code != c.status || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "hunter2") {
			t.Errorf("%s: %d %q %q", name, w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
	}
}

func TestReadyLogsEachChangeOnce(t *testing.T) {
	var out bytes.Buffer
	var away atomic.Bool
	h := start.Ready(func(context.Context) error {
		if away.Load() {
			return errors.New("the database is away")
		}
		return nil
	}, slog.New(slog.NewTextHandler(&out, nil)))
	for i, state := range []bool{false, true, false} {
		away.Store(state)
		var probes sync.WaitGroup
		for range 50 {
			probes.Go(func() { get(h, http.MethodGet) })
		}
		probes.Wait()
		if n := strings.Count(out.String(), "\n"); n != i+1 {
			t.Fatalf("after change %d: %d lines: %s", i+1, n, out.String())
		}
	}
	if !strings.Contains(out.String(), `msg="not ready" error="the database is away"`) {
		t.Errorf("the log does not say why: %s", out.String())
	}
}

// ownError is an error type of a check. A nil pointer of it is an error that is not nil, and its Error panics.
type ownError struct{ text string }

func (e *ownError) Error() string { return e.text }

// Such a check harms the probe that meets it and nothing else: the server drops that connection, and the next probe is answered.
func TestReadyCheckWhoseErrorPanics(t *testing.T) {
	var broken atomic.Bool
	server := httptest.NewUnstartedServer(start.Ready(func(context.Context) error {
		if broken.Load() {
			var none *ownError
			return none
		}
		return nil
	}, quiet()))
	server.Config.ErrorLog = log.New(io.Discard, "", 0) // the server logs the panic
	server.Start()
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	for i, bad := range []bool{true, false, true, false} {
		broken.Store(bad)
		response, err := client.Get(server.URL) //nolint:noctx // the client has a timeout
		if err == nil {
			_ = response.Body.Close()
		}
		if bad && err == nil || !bad && (err != nil || response.StatusCode != http.StatusOK) {
			t.Fatalf("probe %d: %v", i, err)
		}
	}
}

func TestReadyCheckTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start.Ready(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, quiet())
		begun := time.Now()
		if w := get(h, http.MethodGet); w.Code != 503 || time.Since(begun) != 2*time.Second {
			t.Errorf("%d after %s", w.Code, time.Since(begun))
		}
	})
}

// A probe that is given up by its prober does not make the program look not ready.
func TestReadyProberGone(t *testing.T) {
	h := start.Ready(func(ctx context.Context) error { return ctx.Err() }, quiet())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
	if w.Code != 200 {
		t.Errorf("%d", w.Code)
	}
}

// The result of a slow probe that ends after a later one says nothing in the log.
func TestReadyOldResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		var calls atomic.Int32
		h := start.Ready(func(context.Context) error {
			if calls.Add(1) == 1 {
				time.Sleep(time.Second)
				return errors.New("old")
			}
			return nil
		}, slog.New(slog.NewTextHandler(&out, nil)))
		slow := make(chan int)
		go func() { slow <- get(h, http.MethodGet).Code }()
		synctest.Wait()
		get(h, http.MethodGet)
		if code := <-slow; code != 503 {
			t.Errorf("the slow probe: %d", code)
		}
		if strings.Contains(out.String(), "not ready") {
			t.Errorf("an old result was logged: %s", out.String())
		}
	})
}
