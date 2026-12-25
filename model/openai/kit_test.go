package openai_test

import (
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/model/conformance"
	"atoom.id/model/conformance/standin"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/openai"
)

const token = "kit-token-0123456789"

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// kitLimits are small, so that the cases of the limits and of a stalled server take little time.
func kitLimits() *modelv1alpha1.Limits {
	l := openai.DefaultLimits()
	l.TextBytes, l.Pictures, l.PictureBytes, l.PicturePixels = 64<<10, 4, 1<<20, 4<<20
	l.SendPixelsSide, l.AnswerBytes, l.WallMs = 512, 64<<10, 1500
	return l
}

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

// The kit against the driver in this process: at home over loopback, over a Unix socket, on the network and hosted.
func TestKitInProcess(t *testing.T) {
	const reachCase = "a_wider_reach_than_allowed_is_refused"
	for name, c := range map[string]struct {
		reach   modelv1alpha1.Reach
		regions []string
		unix    bool
		price   *modelv1alpha1.Price
		token   bool
	}{
		"loopback": {reach: modelv1alpha1.Reach_REACH_MACHINE, token: true, price: &modelv1alpha1.Price{Currency: "EUR", InputPerMillionMicros: 3, OutputPerMillionMicros: 5_000_000}},
		"unix":     {reach: modelv1alpha1.Reach_REACH_MACHINE, unix: true},
		"network":  {reach: modelv1alpha1.Reach_REACH_NETWORK},
		"hosted":   {reach: modelv1alpha1.Reach_REACH_HOSTED, regions: []string{"eu-1", "eu-2"}, token: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stand := standin.New()
			var address string
			var stop func()
			var err error
			if c.unix {
				sock := filepath.Join(shortDir(t), "s")
				l, lerr := net.Listen("unix", sock)
				if lerr != nil {
					t.Fatal(lerr)
				}
				address, stop = "unix:"+sock, stand.Serve(l)
			} else if address, stop, err = stand.Listen("127.0.0.1:0"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stop)
			var log strings.Builder
			o := openai.Options{
				Address: address, Model: "stand-model", ModelVersion: "v1", EngineVersion: "1", Service: "test", Reach: c.reach,
				Regions: c.regions, Limits: kitLimits(), Price: c.price, Logger: slog.New(slog.NewTextHandler(&syncWriter{b: &log}, nil)),
			}
			if c.token {
				o.TokenFile = tokenFile(t)
			}
			d, err := openai.New(o)
			if err != nil {
				t.Fatal(err)
			}
			client, closeClient := conformance.InProcess(d.Handler())
			t.Cleanup(closeClient)
			opts := conformance.Options{Stand: stand, CallTimeout: 10 * time.Second}
			if c.token {
				opts.Token = token
			}
			skip := ""
			if c.reach == modelv1alpha1.Reach_REACH_MACHINE {
				skip = reachCase
			}
			check(t, conformance.Run(t.Context(), client, opts), skip)
			if m := stand.Malformed(); len(m) != 0 {
				t.Errorf("the stand-in could not read: %v", m)
			}
			// Nothing of an input, of an answer or the token is in the log.
			for _, word := range []string{"atoomkitsecretword", "atoom-kit-secret-place", "[[standin", "red bicycle", token} {
				if strings.Contains(log.String(), word) {
					t.Errorf("the log holds %q", word)
				}
			}
			if !strings.Contains(log.String(), "outcome=ok") {
				t.Errorf("no line for a call")
			}
		})
	}
}

// shortDir is a directory whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "atoom-model-openai.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// TestKit builds the thin main, serves it on a socket and runs the kit through it (conformance.sh runs this test).
func TestKit(t *testing.T) {
	dir := shortDir(t)
	bin, sock := filepath.Join(dir, "openai"), filepath.Join(dir, "s")
	build := exec.Command("go", "build", "-o", bin, "./cmd/openai") //nolint:gosec // a fixed command
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	stand := standin.New()
	address, stop, err := stand.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	cmd := exec.Command(bin, "serve", "--socket", sock, "--address", address, "--model", "stand-model", //nolint:gosec // the program just built
		"--engine-version", "1", "--service", "test", "--reach", "network", "--token-file", tokenFile(t),
		"--text-bytes", "65536", "--pictures", "4", "--picture-bytes", "1048576", "--picture-pixels", "4194304",
		"--picture-side", "512", "--answer-bytes", "65536", "--wall", "1500ms")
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
	check(t, conformance.Run(t.Context(), conformance.Dial(sock), conformance.Options{Stand: stand, Token: token, CallTimeout: 10 * time.Second}), "")
	if m := stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
}
