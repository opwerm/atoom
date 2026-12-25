package scanopenai_test

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"atoom.id/convert/conformance"
	"atoom.id/convert/scan-openai/internal/scantest"
)

// The cases that do not apply: a picture is one page, the text limit is far under 4 MiB, and no picture needs a password.
var skipped = []string{
	"never_an_encrypted_file", "one_page_more_than_the_limit_is_input_cut", "a_large_answer_arrives_whole",
}

func files() []conformance.Files {
	return []conformance.Files{scantest.Files("image/jpeg"), scantest.Files("image/png")}
}

func check(t *testing.T, results []conformance.Result, maySkip ...string) {
	t.Helper()
	if len(results) != 2*len(conformance.Cases()) {
		t.Fatalf("%d results for %d cases and two kinds: %v", len(results), len(conformance.Cases()), results)
	}
	for _, r := range results {
		name := r.Name[:len(r.Name)-len(" [image/png]")]
		if r.Name[len(name):] != " [image/png]" {
			name = r.Name[:len(r.Name)-len(" [image/jpeg]")]
		}
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Skipped != "" && !slices.Contains(maySkip, name) {
			t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
		}
	}
}

func kit() conformance.Options {
	return conformance.Options{CallTimeout: 20 * time.Second, BusyWait: 5 * time.Second, Files: files()}
}

func TestKitInProcess(t *testing.T) {
	s := newStand(t)
	o := s.options()
	o.TextBytes = 4 << 10
	check(t, conformance.Run(t.Context(), serve(t, o), kit()), append(skipped, "a_file_is_not_sent_further_than_allowed")...)
}

// TestKit builds the thin main, serves it on a socket and runs the kit through it (conformance.sh runs this test). The model
// server is a stand-in behind a Unix socket, so the driver's reach is the machine with no port open.
func TestKit(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "atoom-scan.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bin, sock, server := filepath.Join(dir, "scan-openai"), filepath.Join(dir, "s"), filepath.Join(dir, "m")
	build := exec.Command("go", "build", "-o", bin, "./cmd/scan-openai") //nolint:gosec // a fixed command
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	l, err := net.Listen("unix", server)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: &scantest.Server{}, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	driver := exec.Command(bin, "serve", "--socket", sock, "--address", "unix:"+server, "--model", "stand-in", //nolint:gosec // as above
		"--engine-version", "1", "--service", "local", "--reach", "machine", "--text-bytes", "4096")
	driver.Stderr = nil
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
	check(t, conformance.Run(t.Context(), conformance.Dial(sock), kit()), append(skipped, "a_file_is_not_sent_further_than_allowed")...)
}
