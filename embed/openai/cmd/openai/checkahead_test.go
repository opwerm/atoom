package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// long bounds a wait for what comes at once: only a program that is stuck takes this long, however busy the machine.
const long = 2 * time.Minute

func await[T any](t *testing.T, what string, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(long):
		t.Fatal(what)
	}
	return v
}

// The program with --check-ahead, as it serves: the check reaches the server with no call, and the program ends while the renewal
// hangs, also one that could not serve.
func TestServeChecksAhead(t *testing.T) {
	for name, tc := range map[string]struct {
		socket string
		status int
	}{"serving": {"s", 0}, "a socket that cannot be made": {filepath.Join("none", "s"), 1}} {
		t.Run(name, func(t *testing.T) {
			arrived, gone := make(chan string, 16), make(chan struct{}, 16)
			stand := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body) // read, so that the server sees the client leave
				arrived <- r.URL.Path
				<-r.Context().Done()
				gone <- struct{}{}
			}))
			t.Cleanup(stand.Close)
			dir, err := os.MkdirTemp("", "s") // short enough for a socket
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, tc.socket)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan int, 1)
			go func() {
				ended <- run(ctx, []string{"serve", "--socket", socket, "--address", stand.URL, "--model", "m", "--engine-version", "1",
					"--service", "local", "--reach", "machine", "--check-ahead", "--allow-memory-read-by-same-user"}, io.Discard, io.Discard)
			}()
			if tc.status == 0 {
				if got := await(t, "no check with no call", arrived); got != "/v1/embeddings" {
					t.Errorf("the check went to %s", got)
				}
				cancel()
			}
			if got := await(t, "the program did not end", ended); got != tc.status {
				t.Errorf("status %d, want %d", got, tc.status)
			}
			if tc.status == 0 {
				await(t, "the renewal's request was not given up", gone)
			}
		})
	}
}
