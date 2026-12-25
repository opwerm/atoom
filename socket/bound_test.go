package socket_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"atoom.id/socket"
)

func unixGet(path string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
	resp, err := client.Get("http://unix/x")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

var hello = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") })

// A bound socket has its file and takes a connection into its queue before it serves; Serve answers it, and removes the file.
func TestABoundSocketWaitsForServe(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	b, err := socket.Listen(socket.Config{Socket: path, Mode: 0o660})
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("the socket before Serve: %v, %v", fi, err)
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("a connection before Serve: %v", err)
	}
	_ = c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, "/x", hello) }()
	if got, err := unixGet(path); err != nil || got != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("the socket file after Serve: %v", err)
	}
	if err := b.Serve(context.Background(), "/x", hello); err == nil {
		t.Fatal("a second Serve passed")
	}
}

func TestCloseGivesUpABoundSocket(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	b, err := socket.Listen(socket.Config{Socket: path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := socket.Listen(socket.Config{Socket: path}); err == nil {
		t.Fatal("a second Listen on a bound socket passed")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("the socket file after Close: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Serve(context.Background(), "/x", hello); err == nil {
		t.Fatal("Serve after Close passed")
	}
}

func TestListenTLSRefusesWhatServeTLSRefuses(t *testing.T) {
	if _, err := socket.ListenTLS(socket.TLSConfig{Listen: "127.0.0.1:0"}); err == nil {
		t.Fatal("a configuration without a certificate passed")
	}
}
