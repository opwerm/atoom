package main

// A connection that nats.go closes for good ends the program, so that its supervisor starts it again.

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
)

const closedLine = "closed the connection for good"

// errServer speaks just enough of the protocol of NATS to be connected to, and answers the first publish with an -ERR that nats.go does
// not know, on which it closes the connection for good. It never answers the publish itself.
func errServer(t *testing.T) (url string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = c.Write([]byte(`INFO {"server_id":"fake","version":"2.10.0","proto":1,"headers":true,"max_payload":1048576}` + "\r\n"))
				for s := bufio.NewScanner(c); s.Scan(); {
					switch line := s.Text(); {
					case line == "PING":
						_, _ = c.Write([]byte("PONG\r\n"))
					case strings.HasPrefix(line, "HPUB "):
						time.Sleep(200 * time.Millisecond) // the emit is under way
						_, _ = c.Write([]byte("-ERR 'An Error This Client Does Not Know'\r\n"))
					}
				}
			}()
		}
	}()
	return "nats://" + l.Addr().String()
}

// logTo makes the default logger write to the buffer for the test.
func logTo(t *testing.T) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return out
}

func TestAConnectionClosedForGoodEndsTheProgramAfterTheRunningEmitIsAnswered(t *testing.T) {
	log := logTo(t)
	url := errServer(t)
	dir, err := os.MkdirTemp("", "c")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"serve", "--socket", socket, "--url", url, "--stream", "LOG", "--subject", "log.records",
			"--consumer", "writer", "--emitter", "local"}, &bytes.Buffer{}, &bytes.Buffer{})
	}()
	eventually(t, "the socket", func() bool { _, err := os.Lstat(socket); return err == nil })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err = dial(socket).Emit(ctx, connect.NewRequest(&transportv1alpha1.EmitRequest{
		Message: &transportv1alpha1.Message{Id: "running", Payload: []byte("payload")}}))
	if reason, _ := refusal.Reason(err); connect.CodeOf(err) != connect.CodeUnavailable || reason != "engine" {
		t.Errorf("the running emit: %v, want unavailable / engine", err)
	}
	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("serve ended with %d, want 1", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the program goes on with a closed connection")
	}
	got := log.String()
	if strings.Count(got, closedLine) != 1 {
		t.Errorf("want one line:\n%s", got)
	}
	for _, not := range []string{"127.0.0.1", "Does Not Know", "running"} {
		if strings.Contains(got, not) {
			t.Errorf("%q is in the log:\n%s", not, got)
		}
	}
}

func TestANormalStopSaysNothingOfAClosedConnection(t *testing.T) {
	log := logTo(t)
	socket, stop := serveWith(t)
	if err := emitOne(socket); err != nil {
		t.Fatal(err)
	}
	if code := stop(); code != 0 {
		t.Fatalf("serve ended with %d, want 0", code)
	}
	time.Sleep(200 * time.Millisecond) // nats.go calls its handlers on its own goroutine
	if got := log.String(); strings.Contains(got, closedLine) {
		t.Fatalf("%s", got)
	}
}
