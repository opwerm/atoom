package openai_test

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/transcribe/conformance"
	"atoom.id/transcribe/openai"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// The cases that do not apply: the text limit is far under 4 MiB, and the stand-in is on the machine.
var skipped = []string{"a_large_answer_arrives_whole", "a_recording_is_not_sent_further_than_allowed"}

func kit() conformance.Options {
	o := conformance.Options{CallTimeout: 20 * time.Second, BusyWait: 5 * time.Second}
	for _, m := range openai.MediaTypes() {
		o.Files = append(o.Files, speechtest.Files(m))
	}
	return o
}

func check(t *testing.T, results []conformance.Result) {
	t.Helper()
	if want := len(openai.MediaTypes()) * len(conformance.Cases()); len(results) != want {
		t.Fatalf("%d results, want %d: %v", len(results), want, results)
	}
	for _, r := range results {
		name, _, _ := strings.Cut(r.Name, " [")
		may := false
		for _, s := range skipped {
			may = may || s == name
		}
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Skipped != "" && !may {
			t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
		}
	}
}

func TestKitInProcess(t *testing.T) {
	o := options(t, &speechtest.Server{}, &logged{})
	o.TextBytes = 4 << 10
	check(t, conformance.Run(t.Context(), serve(t, o), kit()))
}

// TestKit builds the thin main, serves it on a socket and runs the kit through it (conformance.sh runs this test). The speech
// server is a stand-in behind a Unix socket, so the driver's reach is the machine with no port open.
func TestKit(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "atoom-transcribe.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bin, sock, server := filepath.Join(dir, "atoom-transcribe-openai"), filepath.Join(dir, "s"), filepath.Join(dir, "m")
	build := exec.Command("go", "build", "-o", bin, "./cmd/openai") //nolint:gosec // a fixed command
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	l, err := net.Listen("unix", server)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: &speechtest.Server{}, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	driver := exec.Command(bin, "serve", "--socket", sock, "--address", "unix:"+server, "--model", "stand-in", //nolint:gosec // as above
		"--engine-version", "1", "--service", "local", "--reach", "machine", "--text-bytes", "4096")
	if err := driver.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = driver.Process.Signal(syscall.SIGTERM)
		if err := driver.Wait(); err != nil {
			t.Errorf("the driver ended: %v", err)
		}
	})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := net.Dial("unix", sock); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal("the driver did not listen")
		}
	}
	check(t, conformance.Run(t.Context(), conformance.Dial(sock), kit()))
}
