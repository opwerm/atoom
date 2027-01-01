package start_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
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

// heldLog holds up the first line until it is released, and keeps the messages in the order they were written.
type heldLog struct {
	slog.Handler
	entered, release chan struct{}
	mu               sync.Mutex
	messages         []string
}

func (l *heldLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *heldLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	first := len(l.messages) == 0
	l.messages = append(l.messages, r.Message)
	l.mu.Unlock()
	if first {
		close(l.entered)
		<-l.release
	}
	return nil
}

// A log that hangs holds up one probe and no other, and the lines of the changes made meanwhile follow in their order.
func TestReadySlowLog(t *testing.T) {
	log := &heldLog{Handler: slog.DiscardHandler, entered: make(chan struct{}), release: make(chan struct{})}
	var away atomic.Bool
	h := start.Ready(func(context.Context) error {
		if away.Load() {
			return errors.New("away")
		}
		return nil
	}, slog.New(log))
	probed := func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			get(h, http.MethodGet)
		}()
		return done
	}
	writer := probed()
	<-log.entered
	for _, state := range []bool{false, true, false} { // no change, then two
		away.Store(state)
		select {
		case <-probed():
		case <-time.After(10 * time.Second):
			close(log.release)
			t.Fatal("a probe waits for the log")
		}
	}
	close(log.release)
	<-writer
	if want := []string{"ready", "not ready", "ready"}; !slices.Equal(log.messages, want) {
		t.Errorf("%q, want %q", log.messages, want)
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
