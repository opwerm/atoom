package socket

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"
)

// An Accept that waits for a place ends as soon as the listener is closed: it does not wait for a place to be freed.
func TestAnAcceptThatWaitsForAPlaceEndsWhenTheListenerIsClosed(t *testing.T) {
	below, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := newGate(below, 1, -1, slog.New(slog.DiscardHandler))
	for range 2 {
		c, err := net.Dial("tcp", below.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
	}
	first, err := g.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	done := make(chan error, 1)
	go func() {
		_, err := g.Accept()
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the second Accept did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Accept did not end")
	}
}

// A call that its client gave up before its turn is not examined and takes no room.
func TestACallGivenUpBeforeItsTurnIsNotExamined(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n := &gated{g: &gate{}}
	if n.examine(ctx) || n.calls != 0 {
		t.Errorf("examined, %d calls counted", n.calls)
	}
}
