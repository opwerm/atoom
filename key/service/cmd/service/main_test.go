package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atoom.id/common/harden"
	atoomsocket "atoom.id/socket"
)

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const rootDecl = `{"purposes":[{"name":"r","algorithm":"ROOT","operations":["decrypt"]}]}`

// away is an address where nothing listens.
const away = "http://127.0.0.1:1"

func TestTheProcessIsHardenedBeforeTheFirstRequest(t *testing.T) {
	calls := 0
	process, swap := hardenProcess, onSwapLoss
	t.Cleanup(func() { hardenProcess, onSwapLoss = process, swap })
	hardenProcess = func(harden.Options) (harden.Report, error) {
		calls++
		return harden.Report{}, errors.New("refused here")
	}
	onSwapLoss = func(func(error)) {}
	flags := []string{"--address", away, "--seal-purpose", "keys", "--purposes", write(t, rootDecl)}
	for i, args := range [][]string{
		append([]string{"serve", "--socket", filepath.Join(t.TempDir(), "s")}, flags...),
		append([]string{"check"}, flags...),
		append([]string{"proof", "--root", "r", "--out", filepath.Join(t.TempDir(), "p")}, flags...),
	} {
		var out, said bytes.Buffer
		if code := run(context.Background(), args, &out, &said); code != 1 || calls != i+1 || !strings.Contains(said.String(), "refused here") {
			t.Errorf("%s: status %d, %d calls: %s", args[0], code, calls, &said)
		}
	}
}

func TestAServiceThatIsAwayHasItsOwnExitStatus(t *testing.T) {
	process, swap := hardenProcess, onSwapLoss
	t.Cleanup(func() { hardenProcess, onSwapLoss = process, swap })
	hardenProcess = func(harden.Options) (harden.Report, error) { return harden.Report{}, nil }
	onSwapLoss = func(func(error)) {}
	decl := write(t, `{"purposes":[{"name":"r","algorithm":"ROOT","operations":["encrypt","decrypt"]}]}`)
	var out, said bytes.Buffer
	args := []string{"check", "--address", away, "--seal-purpose", "keys", "--try-timeout", "1s", "--purposes", decl}
	if code := run(context.Background(), args, &out, &said); code != exitAway {
		t.Errorf("status %d: %s", code, &said)
	}
	// The program's name is said once, though the library's errors begin with the same word.
	if line := said.String(); !strings.Contains(line, "service: the key service: capabilities, without a sign-in: ") || strings.Contains(line, "service: service:") {
		t.Errorf("%s", line)
	}
}

func TestTheCallerOfASocketIsItsUid(t *testing.T) {
	if name := peerName(context.Background()); name != "" {
		t.Errorf("a context of no call names %q", name)
	}
	dir, err := os.MkdirTemp("", "s") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	ctx, stop := context.WithCancel(context.Background())
	named := make(chan string, 1)
	served := make(chan error, 1)
	go func() {
		served <- atoomsocket.Serve(ctx, atoomsocket.Config{Socket: path}, "/", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			named <- peerName(r.Context())
		}))
	}()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}}
	defer client.CloseIdleConnections()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		res, err := client.Get("http://key/")
		if err == nil {
			_ = res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	if name, want := <-named, fmt.Sprintf("uid %d", os.Getuid()); name != want {
		t.Errorf("%q, want %q", name, want)
	}
}

func TestUsage(t *testing.T) {
	process := hardenProcess
	t.Cleanup(func() { hardenProcess = process })
	hardenProcess = func(harden.Options) (harden.Report, error) { return harden.Report{}, nil }
	decl := write(t, rootDecl)
	for name, args := range map[string][]string{
		"nothing":            {},
		"an unknown command": {"rotate"},
		"a token in a flag":  {"serve", "--token", "x"},
		"no socket":          {"serve", "--address", away, "--seal-purpose", "keys", "--purposes", decl},
		"no address":         {"check", "--seal-purpose", "keys", "--purposes", decl},
		"no purposes":        {"check", "--address", away, "--seal-purpose", "keys"},
		"no seal purpose":    {"check", "--address", away, "--purposes", decl},
		"a target twice":     {"check", "--target", "r=a/b", "--target", "r=a/c"},
		"a target unnamed":   {"check", "--target", "r=a"},
		"a proof of no file": {"proof", "--address", away, "--seal-purpose", "keys", "--purposes", decl},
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
