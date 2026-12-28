package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/key/conformance"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/socket/sockettest"
)

// The commands of the sealed keys against a key service that is not there. Against a real seal block they are tested in tools/interop.

// sealedProgram writes the settings of one ES256 key, its sealed file, the purposes, a CA file and a token. Nothing listens at the
// address of the service.
func sealedProgram(t *testing.T, maxWait string) (dir, settings, purposes string) {
	t.Helper()
	dir = t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("ca.pem", string(sockettest.NewCA(t, "main test CA").PEM))
	write("token", "a-token")
	write("signing.sealed.json", `{"version":1,"algorithm":"ES256","purpose":"keys","scope":"site-1.signing",`+
		`"address":["atoom.key.sealed.v1","site-1","signing","ES256"],"envelope":"AAAA"}`)
	settings = write("settings.json", `{"installation":"site-1",`+
		`"service":{"address":"127.0.0.1:1","caFile":"ca.pem","tokenFile":"token","purpose":"keys"},`+
		`"keys":{"signing":{"file":"signing.sealed.json","scope":"site-1.signing","keyId":"the-key"}},"maxWait":"`+maxWait+`"}`)
	purposes = write("purposes.json", `{"purposes":[{"name":"signing","algorithm":"ES256","operations":["sign"]}]}`)
	return dir, settings, purposes
}

func TestServeAnswersKeysUntilTheyAreOpen(t *testing.T) {
	_, settings, purposes := sealedProgram(t, "0s")
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	done := make(chan int, 1)
	var out, errb bytes.Buffer
	go func() {
		done <- run([]string{"serve", "--socket", socket, "--settings", settings, "--purposes", purposes}, &out, &errb)
	}()
	deadline := time.Now().Add(10 * time.Second)
	client := conformance.Dial(socket)
	for {
		if fi, err := os.Lstat(socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
			break
		}
		select {
		case code := <-done:
			t.Fatalf("serve returned early: %d %s", code, errb.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the socket did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx := context.Background()
	_, capsErr := client.Capabilities(ctx, connect.NewRequest(&keyv1alpha1.CapabilitiesRequest{}))
	_, signErr := client.Sign(ctx, connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "signing", Digest: make([]byte, 32), Algorithm: "ES256"}))
	_, ensureErr := client.Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: "signing", Algorithm: "ES256"}))
	for _, err := range []error{capsErr, signErr, ensureErr} {
		reason, _ := refusal.Reason(err)
		if connect.CodeOf(err) != connect.CodeUnavailable || reason != "keys" {
			t.Errorf("while waiting: %v, reason %q; want unavailable, keys", err, reason)
		}
	}
	p, _ := os.FindProcess(os.Getpid())
	_ = p.Signal(os.Interrupt)
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("a stop signal in a wait: exit %d (%s)", code, errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not end")
	}
	if _, err := os.Lstat(socket); err == nil {
		t.Error("the socket is left behind")
	}
}

func TestServeEndsWithStatus1WhenItGivesUp(t *testing.T) {
	_, settings, purposes := sealedProgram(t, "200ms")
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	var errb bytes.Buffer
	code := run([]string{"serve", "--socket", filepath.Join(dir, "s"), "--settings", settings, "--purposes", purposes}, &bytes.Buffer{}, &errb)
	if code != 1 || !strings.Contains(errb.String(), "longest wait") {
		t.Fatalf("exit %d (%s)", code, errb.String())
	}
}

func TestSettingsThatDoNotHoldStopTheStart(t *testing.T) {
	dir, settings, purposes := sealedProgram(t, "0s")
	if err := os.Remove(filepath.Join(dir, "signing.sealed.json")); err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	code := run([]string{"serve", "--socket", filepath.Join(dir, "s"), "--settings", settings, "--purposes", purposes}, &bytes.Buffer{}, &errb)
	if code != 1 || !strings.Contains(errb.String(), `key "signing"`) || strings.Contains(errb.String(), dir) {
		t.Fatalf("exit %d (%s)", code, errb.String())
	}
}

func TestSealedUsage(t *testing.T) {
	_, settings, purposes := sealedProgram(t, "0s")
	for _, args := range [][]string{
		{"serve", "--socket", "/x", "--settings", settings},
		{"serve", "--socket", "/x", "--purposes", purposes},
		{"serve", "--socket", "/x", "--purposes", purposes, "--settings", settings, "--state-dir", "/y"},
		{"serve", "--socket", "/x", "--purposes", purposes, "--settings", settings, "--lab-root"},
		{"seal-key"},
		{"seal-key", "--settings", settings, "--purpose", "signing", "--algorithm", "ES256"},
		{"seal-key", "--settings", settings, "--purpose", "signing", "--algorithm", "HS256", "--out", "-"},
		{"seal-key", "--settings", settings, "--purpose", "signing", "--algorithm", "ES256", "--out", "-", "more"},
		{"seal-root-version", "--settings", settings, "--purpose", "signing"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || out.Len() != 0 {
			t.Errorf("run(%v) = %d, want 2 (%s)", args, code, errb.String())
		}
	}
}

// --out never replaces a file, and a seal that fails writes none.
func TestSealLeavesFilesAlone(t *testing.T) {
	dir, settings, _ := sealedProgram(t, "200ms")
	old := filepath.Join(dir, "old.sealed.json")
	if err := os.WriteFile(old, []byte("the way back"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"seal-key", "--settings", settings, "--purpose", "signing", "--algorithm", "ES256", "--out", old},
		{"seal-root-version", "--settings", settings, "--purpose", "signing", "--out", old},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), "never replaced") {
			t.Errorf("%v: %d %s", args[0], code, errb.String())
		}
	}
	if raw, err := os.ReadFile(old); err != nil || string(raw) != "the way back" { //nolint:gosec // the test's file
		t.Errorf("the file changed: %q %v", raw, err)
	}
	// The service is not there: nothing is written and nothing is printed.
	out := filepath.Join(dir, "new.sealed.json")
	var stdout, errb bytes.Buffer
	if code := run([]string{"seal-key", "--settings", settings, "--purpose", "signing", "--algorithm", "ES256", "--out", out}, &stdout, &errb); code != 1 {
		t.Fatalf("exit %d (%s)", code, errb.String())
	}
	if _, err := os.Lstat(out); err == nil || stdout.Len() != 0 {
		t.Errorf("a file or a line of a key that was not sealed: %s", stdout.String())
	}
}
