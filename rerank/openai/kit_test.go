package openai_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"atoom.id/model/modeltest"
	"atoom.id/rerank/conformance"
)

// Skips of a driver of the machine whose check passes.
var machine = []string{"a_wider_reach_than_allowed_is_refused", "a_failed_score_check_denies_every_call"}

func check(t *testing.T, results []conformance.Result) {
	t.Helper()
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results for %d cases", len(results), len(conformance.Cases()))
	}
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Skipped != "" && !slices.Contains(machine, r.Name) {
			t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
		}
	}
}

// The kit against the driver in this process.
func TestKitInProcess(t *testing.T) {
	s := newStand(t, 20*time.Millisecond)
	c := driver(t, options(s.url))
	check(t, conformance.Run(t.Context(), c, conformance.Options{CallTimeout: 20 * time.Second}))
	if m := s.stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
}

// With a server that embeds and does not re-rank, every call is denied: llama.cpp answers 501.
func TestKitAgainstAServerThatDoesNotRank(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotImplemented) }))
	t.Cleanup(srv.Close)
	c := driver(t, options(srv.URL))
	res, err := call(t, c, "q", "a candidate")
	if reasonOf(err) != "denied" || res != nil {
		t.Errorf("%v %v", res, err)
	}
}

// shortDir is a directory whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "atoom-rerank-openai.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// TestKit builds the thin main, serves it on a socket and runs the kit through it (conformance.sh runs this test). The model
// server is a stand-in behind a Unix socket, so the driver's reach is the machine with no port open.
func TestKit(t *testing.T) {
	dir := shortDir(t)
	bin, sock, server := filepath.Join(dir, "openai"), filepath.Join(dir, "s"), filepath.Join(dir, "m")
	build := exec.Command("go", "build", "-o", bin, "./cmd/openai") //nolint:gosec // a fixed command
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	s := &stand{stand: modeltest.New()}
	l, err := net.Listen("unix", server)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s.handler(20 * time.Millisecond), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	cmd := exec.Command(bin, "serve", "--socket", sock, "--address", "unix:"+server, "--model", "stand-model", //nolint:gosec // the program just built
		"--engine-version", "1", "--service", "test", "--reach", "machine", "--server-batch", "3")
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("the driver ended with %v", err)
		}
	})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the socket did not appear")
		}
	}
	check(t, conformance.Run(t.Context(), conformance.Dial(sock), conformance.Options{CallTimeout: 20 * time.Second}))
	if m := s.stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
}
