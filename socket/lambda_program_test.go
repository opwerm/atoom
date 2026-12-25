package socket_test

import (
	"context"
	"io"
	"net/http/httptest"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/socket"
)

// A program with listeners of its own: no --socket is added, the extension registers when the program says it is ready and not before,
// and SHUTDOWN stops the program.
func TestLambdaProgramMainAsAnExtension(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Setenv(socket.LambdaRuntimeAPIEnv, strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("ATOOM_PROG_ARGS", `["--config","/var/task/p.json"]`)
	var got []string
	code := socket.LambdaProgramMain([]string{"/opt/extensions/atoom-prog"}, []string{"serve"}, io.Discard, func(a []string, ready func()) int {
		got = a
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		time.Sleep(100 * time.Millisecond)
		if api.registered.Load() {
			t.Error("registered before ready")
		}
		ready()
		ready()
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(10 * time.Second):
			t.Error("no SIGTERM on SHUTDOWN")
			return 1
		}
	})
	if code != 0 {
		t.Fatalf("code %d", code)
	}
	if !slices.Equal(got, []string{"serve", "--config", "/var/task/p.json"}) {
		t.Fatalf("args %q", got)
	}
	if api.name.Load() != "atoom-prog" {
		t.Fatalf("registered as %v", api.name.Load())
	}
}

// A program that ends before it is ready ends the extension's side with it, with its own status.
func TestLambdaProgramMainThatFailsBeforeItIsReady(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Setenv(socket.LambdaRuntimeAPIEnv, strings.TrimPrefix(srv.URL, "http://"))
	if code := socket.LambdaProgramMain([]string{"/opt/extensions/atoom-prog"}, nil, io.Discard, func([]string, func()) int { return 2 }); code != 2 {
		t.Fatalf("code %d", code)
	}
	if api.registered.Load() {
		t.Fatal("registered")
	}
}

func TestLambdaProgramMainWithArgumentsRunsAsAProgram(t *testing.T) {
	t.Setenv(socket.LambdaRuntimeAPIEnv, "127.0.0.1:1")
	var got []string
	code := socket.LambdaProgramMain([]string{"atoom-prog", "version"}, []string{"serve"}, io.Discard, func(a []string, ready func()) int {
		got = a
		ready()
		return 0
	})
	if code != 0 || !slices.Equal(got, []string{"version"}) {
		t.Fatalf("code %d, args %q", code, got)
	}
}
