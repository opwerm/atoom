package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUsageErrors(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "good.json"), filepath.Join(dir, "bad.json")
	for name, text := range map[string]string{good: `{"languages": ["en"]}`, bad: `{"languages": ["klingon"]}`} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, a, b := filepath.Join(dir, "x.db"), filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, args := range [][]string{
		nil,
		{"nope"},
		{"serve"},
		{"serve", "--db", db},
		{"serve", "--db", db, "--declaration", good, "--socket", a},
		{"serve", "--db", db, "--declaration", good, "--socket", a, "--read-socket", a},
		{"serve", "--declaration", good, "--socket", a, "--read-socket", b},
		{"serve", "--db", db, "--declaration", bad, "--socket", a, "--read-socket", b},
		{"serve", "--db", db, "--declaration", filepath.Join(dir, "none"), "--socket", a, "--read-socket", b},
		{"serve", "--db", db, "--declaration", good, "--socket", a, "--read-socket", b, "extra"},
		{"serve", "--db", db, "--declaration", good, "--socket", a, "--read-socket", b, "--read-allow-uid", "x"},
		{"serve", "--db", db, "--declaration", good, "--socket", a, "--read-socket", b, "--allow-any-uid", "--allow-uid", "1"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("%v: exit %d, want 2 (%s)", args, code, errOut.String())
		}
	}
	if _, err := os.Stat(db); err == nil {
		t.Error("a usage error made the file")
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
