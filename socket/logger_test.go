package socket_test

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"atoom.id/socket"
)

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A refusal is logged by the logger of the server that refused, so that a program with several sockets says whose refusal it is.
func TestARefusalIsLoggedByTheServersLogger(t *testing.T) {
	out := &syncBuffer{}
	path := filepath.Join(shortDir(t), "s")
	b, err := socket.Listen(socket.Config{
		Socket: path,
		Allow:  socket.AllowUIDs(1<<31 - 1),
		Logger: slog.New(slog.NewTextHandler(out, nil)).With("instance", "records"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, "/x", hello) }()
	if _, err := unixGet(path); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "call refused") || !strings.Contains(got, "instance=records") {
		t.Fatalf("the log: %q", got)
	}
}
