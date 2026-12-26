//go:build linux

package pdf_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"atoom.id/convert/conformance"
	"atoom.id/convert/pdf/internal/pdftest"
)

// The built driver passes the kit through its socket: with no setting, and with a text limit over 4 MiB, so that the case of the
// large answer runs (convert/pdf/conformance.sh runs this test). That case needs more CPU and wall time than the defaults give.
func TestKit(t *testing.T) {
	for name, tc := range map[string]struct {
		flags   []string
		skipped []string
	}{
		"default": {nil, []string{"a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"}},
		"large": {
			[]string{"--text-bytes", "6291456", "--pages", "100", "--concurrency", "1", "--wall", "2m", "--cpu", "90s"},
			[]string{"a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A UNIX socket path holds about 108 bytes: the directory is a short one.
			dir, err := os.MkdirTemp("/tmp", "atoom-pdf-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "s")
			cmd := exec.Command(driverBin, append([]string{"serve", "--socket", socket, "--scratch", t.TempDir()}, tc.flags...)...) //nolint:gosec // the built driver
			cmd.Stdout, cmd.Stderr = os.Stderr, nil
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
			for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(socket); err == nil {
					break
				}
				if time.Since(start) > time.Minute {
					t.Fatal("the socket did not appear")
				}
			}
			runKit(t, socket, tc.skipped)
		})
	}
}

// The kit against a driver that already serves a socket: container-test.sh runs it against the image.
func TestContainer(t *testing.T) {
	socket := os.Getenv("ATOOM_PDF_SOCKET")
	if socket == "" {
		t.Skip("run by container-test.sh, which sets ATOOM_PDF_SOCKET")
	}
	runKit(t, socket, []string{"a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"})
}

// runKit runs every case of the kit against the driver on the socket; only those in skip may be skipped.
func runKit(t *testing.T, socket string, skip []string) {
	t.Helper()
	var names, skipped []string
	began := time.Now()
	results := conformance.Run(t.Context(), conformance.Dial(socket), conformance.Options{
		Files: []conformance.Files{pdftest.Files()}, BusyWait: 30 * time.Second, CallTimeout: 3 * time.Minute,
	})
	for _, r := range results {
		names = append(names, r.Name)
		if r.Skipped != "" {
			skipped = append(skipped, r.Name)
		}
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
	}
	t.Logf("%d cases in %v", len(results), time.Since(began))
	if !slices.Equal(names, slices.Concat(conformance.Cases(), conformance.DrawCases())) {
		t.Errorf("cases run: %q", names)
	}
	if !slices.Equal(skipped, skip) {
		t.Errorf("cases skipped: %q, want %q", skipped, skip)
	}
}
