package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUsageErrors(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	if err := os.WriteFile(good, []byte(`{"languages": ["en"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	full := []string{"serve", "--declaration", good, "--socket", filepath.Join(dir, "a"), "--read-socket", filepath.Join(dir, "b")}
	for _, args := range [][]string{
		nil,
		{"nope"},
		{"serve"},
		full[:5],
		append(full[:7:7], "extra"),
		append(full[:7:7], "--schema", "Bad-Name"),
		append(full[:7:7], "--schema", "pg_x"),
		append(full[:7:7], "--port", "70000"),
		append(full[:7:7], "--read-allow-uid", "x"),
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("%v: exit %d, want 2 (%s)", args, code, errOut.String())
		}
	}
	// A server that is not there: exit 1, and no word of the password.
	startWait = time.Second
	var errOut bytes.Buffer
	code := run(append(full[:7:7], "--dsn", "host=127.0.0.1 port=1 user=u password=s3cret dbname=d sslmode=disable connect_timeout=2"), &bytes.Buffer{}, &errOut)
	if code != 1 || strings.Contains(errOut.String(), "s3cret") {
		t.Errorf("no server: exit %d, %s", code, errOut.String())
	}
}

func TestVersion(t *testing.T) {
	for _, a := range []string{"version", "--version"} {
		var out bytes.Buffer
		if code := run([]string{a}, &out, &bytes.Buffer{}); code != 0 || strings.TrimSpace(out.String()) == "" {
			t.Errorf("%s: exit %d, %q", a, code, out.String())
		}
	}
}
