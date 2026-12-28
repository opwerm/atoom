package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atoom.id/common/harden"
)

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestARootIsHardenedBeforeTheFirstRequestAndSigningKeysAreNot(t *testing.T) {
	calls := 0
	process, swap := hardenProcess, onSwapLoss
	t.Cleanup(func() { hardenProcess, onSwapLoss = process, swap })
	hardenProcess = func(harden.Options) (harden.Report, error) {
		calls++
		return harden.Report{}, errors.New("refused here")
	}
	onSwapLoss = func(func(error)) {}
	serveArgs := func(purposes string) []string {
		return []string{"serve", "--socket", filepath.Join(t.TempDir(), "s"), "--address", "http://127.0.0.1:1",
			"--token-file", write(t, "t"), "--purposes", write(t, purposes)}
	}
	var out, said bytes.Buffer
	if code := run(context.Background(), serveArgs(`{"purposes":[{"name":"r","algorithm":"ROOT","operations":["decrypt"]}]}`), &out, &said); code != 1 || calls != 1 || !strings.Contains(said.String(), "refused here") {
		t.Errorf("a root: status %d, %d calls: %s", code, calls, &said)
	}
	said.Reset()
	// No server at the address: the start ends at the check of the keys.
	if code := run(context.Background(), serveArgs(`{"purposes":[{"name":"s","algorithm":"ES256","operations":["sign"]}]}`), &out, &said); code != 1 || calls != 1 || !strings.Contains(said.String(), `"s"`) {
		t.Errorf("signing keys: status %d, %d calls: %s", code, calls, &said)
	}
}

func TestUsage(t *testing.T) {
	purposes := write(t, `{"purposes":[{"name":"s","algorithm":"ES256","operations":["sign"]}]}`)
	for name, args := range map[string][]string{
		"nothing":            {},
		"an unknown command": {"rotate"},
		"a token in a flag":  {"serve", "--token", "x"},
		"no socket":          {"serve", "--address", "https://127.0.0.1:1", "--token-file", "t", "--purposes", purposes},
		"no address":         {"check", "--token-file", "t", "--purposes", purposes},
		"no sign-in":         {"check", "--address", "https://127.0.0.1:1", "--purposes", purposes},
		"a key twice":        {"check", "--key", "s=a", "--key", "s=b"},
	} {
		var out, said bytes.Buffer
		if code := run(context.Background(), args, &out, &said); code != 2 {
			t.Errorf("%s: status %d: %s", name, code, &said)
		}
	}
	var out, said bytes.Buffer
	if code := run(context.Background(), []string{"version"}, &out, &said); code != 0 || out.Len() == 0 {
		t.Errorf("version: %d %s", code, &out)
	}
}
