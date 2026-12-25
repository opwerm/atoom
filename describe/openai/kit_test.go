package openai_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"atoom.id/describe/conformance"
	"atoom.id/describe/openai"
	"atoom.id/model"
	"atoom.id/model/modeltest"
)

func check(t *testing.T, results []conformance.Result, maySkip string) {
	t.Helper()
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results for %d cases", len(results), len(conformance.Cases()))
	}
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
		if r.Skipped != "" && r.Name != maySkip {
			t.Errorf("%s: skipped: %s", r.Name, r.Skipped)
		}
	}
}

// The kit against the driver in this process, in the two ways of asking that the stand-in's plain answer serves.
func TestKitInProcess(t *testing.T) {
	const reachCase = "a_wider_reach_than_allowed_is_refused"
	for name, c := range map[string]struct {
		ask     string
		reach   model.Reach
		regions []string
		skip    string
	}{
		"text":          {ask: openai.AskText, reach: model.ReachMachine, skip: reachCase},
		"text and scan": {ask: openai.AskTextAndScan, reach: model.ReachNetwork},
		"hosted":        {reach: model.ReachHosted, regions: []string{"eu-1", "eu-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStand(t)
			o := s.options()
			o.Ask, o.Client.Reach, o.Client.Regions = c.ask, c.reach, c.regions
			client := serve(t, o)
			check(t, conformance.Run(t.Context(), client, conformance.Options{CallTimeout: 10 * time.Second}), c.skip)
			if m := s.stand.Malformed(); len(m) != 0 {
				t.Errorf("the stand-in could not read: %v", m)
			}
		})
	}
}

// shortDir is a directory whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "atoom-describe-openai.")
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
	stand := modeltest.New()
	l, err := net.Listen("unix", server)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stand.Serve(l))
	cmd := exec.Command(bin, "serve", "--socket", sock, "--address", "unix:"+server, "--model", "stand-model", //nolint:gosec // the program just built
		"--engine-version", "1", "--service", "test", "--reach", "machine", "--picture-bytes", "1048576", "--picture-pixels", "4194304",
		"--picture-side", "512", "--wall", "1500ms")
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
	check(t, conformance.Run(t.Context(), conformance.Dial(sock), conformance.Options{CallTimeout: 10 * time.Second}), "a_wider_reach_than_allowed_is_refused")
	if m := stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
}
