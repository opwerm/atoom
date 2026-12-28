package openai_test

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

	"atoom.id/embed"
	"atoom.id/embed/conformance"
	"atoom.id/model/modeltest"
)

func check(t *testing.T, results []conformance.Result, maySkip ...string) {
	t.Helper()
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results for %d cases", len(results), len(conformance.Cases()))
	}
	skip := map[string]bool{}
	for _, s := range maySkip {
		skip[s] = true
	}
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Skipped != "" && !skip[r.Name] {
			t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
		}
	}
}

// Skips of a driver of the machine that takes pictures, whose checks pass.
var seeingMachine = []string{
	"a_wider_reach_than_allowed_is_refused", "a_failed_space_check_denies_every_call",
	"a_wider_reach_than_allowed_is_refused_for_a_picture", "a_failed_picture_check_denies_pictures_only",
}

// Skips of a driver of the machine that takes none: the cases of pictures too.
var machine = append(slices.Clone(seeingMachine),
	conformance.Cases()[slices.Index(conformance.Cases(), "a_picture_has_a_vector_of_the_form"):]...)

// The kit against the driver with pictures, over a stand-in that reads them.
func TestKitWithPictures(t *testing.T) {
	s := newStand(t, 20*time.Millisecond)
	_, c := driver(t, seeingOptions(s.url, cardOf(t, pictured)))
	check(t, conformance.Run(t.Context(), c, conformance.Options{CallTimeout: 20 * time.Second}), seeingMachine...)
	if m := s.stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
}

// The kit against the driver in this process, with a limit of tokens and without one.
func TestKitInProcess(t *testing.T) {
	for name, tokens := range map[string]uint32{"bytes alone": 0, "tokens": 512} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStand(t, 20*time.Millisecond)
			o := options(s.url, cardOf(t, nil))
			o.Limits = embed.DefaultLimits()
			o.Limits.TextTokens = tokens
			_, c := driver(t, o)
			check(t, conformance.Run(t.Context(), c, conformance.Options{CallTimeout: 20 * time.Second}), machine...)
			if m := s.stand.Malformed(); len(m) != 0 {
				t.Errorf("the stand-in could not read: %v", m)
			}
		})
	}
}

// With the built-in card and a server that is not its model, the kit holds the denial.
func TestKitFailedCheck(t *testing.T) {
	s := newStand(t, 0)
	_, c := driver(t, options(s.url, ""))
	results := conformance.Run(t.Context(), c, conformance.Options{CallTimeout: 10 * time.Second, FailedCheck: true})
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Name == "a_failed_space_check_denies_every_call" && r.Skipped != "" {
			t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
		}
	}
}

// shortDir is a directory whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "atoom-embed-openai.")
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
		"--engine-version", "1", "--service", "test", "--reach", "machine", "--card-file", cardOf(t, pictured), "--text-tokens", "512",
		"--server-batch", "3", "--pictures", "llama.cpp", "--picture-tokens", "280")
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
	check(t, conformance.Run(t.Context(), conformance.Dial(sock), conformance.Options{CallTimeout: 20 * time.Second}), seeingMachine...)
	if m := s.stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
	if s.requests("/tokenize") == 0 {
		t.Error("the program counted no tokens")
	}
}
