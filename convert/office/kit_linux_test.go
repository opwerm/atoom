//go:build linux

package office_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"atoom.id/convert/conformance"
	"atoom.id/convert/office/internal/officetest"
)

// The built driver passes the kit through its socket: with no setting, and with a text limit over 4 MiB, so that the case of the
// large answer runs (convert/office/conformance.sh runs this test).
func TestKit(t *testing.T) {
	for name, tc := range map[string]struct {
		flags   []string
		skipped []string
	}{
		"default": {nil, []string{"one_page_more_than_the_limit_is_input_cut", "a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed"}},
		"large": {
			[]string{"--text-bytes", "6291456", "--concurrency", "1", "--wall", "2m", "--cpu", "90s"},
			[]string{"one_page_more_than_the_limit_is_input_cut", "a_file_is_not_sent_further_than_allowed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A UNIX socket path holds about 108 bytes: the directory is a short one.
			dir, err := os.MkdirTemp("/tmp", "atoom-office-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "s")
			cmd := exec.Command(driverBin, append([]string{"serve", "--socket", socket}, tc.flags...)...) //nolint:gosec // the built driver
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
			var skipped []string
			began := time.Now()
			results := conformance.Run(t.Context(), conformance.Dial(socket), conformance.Options{
				Files: officetest.AllFiles(), BusyWait: 30 * time.Second, CallTimeout: 3 * time.Minute,
			})
			for _, r := range results {
				// The name of a case of one media type ends with the type in brackets.
				name, _, _ := strings.Cut(r.Name, " ")
				if r.Skipped != "" {
					skipped = append(skipped, name)
				}
				if r.Err != nil {
					t.Errorf("%s: %v", r.Name, r.Err)
				}
			}
			t.Logf("%d cases in %v", len(results), time.Since(began))
			if want := len(officetest.AllFiles()) * len(conformance.Cases()); len(results) != want {
				t.Errorf("%d cases run, want %d", len(results), want)
			}
			// The kinds with one part and the kinds with parts skip the same cases, each for its own reason.
			slices.Sort(skipped)
			skipped = slices.Compact(skipped)
			want := slices.Sorted(slices.Values(tc.skipped))
			if !slices.Equal(skipped, want) {
				t.Errorf("cases skipped: %q, want %q", skipped, want)
			}
		})
	}
}
