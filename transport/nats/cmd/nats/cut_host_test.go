package main

// A cut as a host's own connection meets it, and what the driver hands nats.go during one.

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"atoom.id/transport/nats"
)

// counted counts the publishes handed to nats.go.
type counted struct {
	jetstream.JetStream
	publishes atomic.Int64
}

func (c *counted) PublishMsg(ctx context.Context, m *natsgo.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	c.publishes.Add(1)
	return c.JetStream.PublishMsg(ctx, m, opts...)
}

// A publish that nats.go refuses during a cut leaves an entry in its table of awaited answers until the connection closes, so the driver
// makes none while it sees no connection: it waits.
func TestAnEmitThatWaitsThroughALongCutHandsNATSNothingUntilTheConnectionIsBack(t *testing.T) {
	b := newBroker(t)
	_, nc, js := driver(t, b.url())
	c := &counted{JetStream: js}
	svc, err := nats.New(nats.Options{JetStream: c, Stream: "LOG", Subject: "log.records", Consumer: "writer", Emitter: "test@host", Create: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	b.stop()
	eventually(t, "the connection is seen to be away", func() bool { return !nc.IsConnected() })
	c.publishes.Store(0)
	done := make(chan error)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done <- emitID(ctx, svc, "waiting")
	}()
	time.Sleep(3 * time.Second)
	if n := c.publishes.Load(); n != 0 {
		t.Fatalf("%d publishes during the cut, want none", n)
	}
	b.start()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := c.publishes.Load(); n < 1 || n > 2 {
		t.Fatalf("%d publishes, want 1 or 2", n)
	}
	settle(t, nc)
	if n := stored(t, js); n != 2 {
		t.Fatalf("%d messages, want 2", n)
	}
}

// A host that leaves the reconnect buffer as nats.go has it: the driver hands it nothing during a cut, and says once what to set.
func TestAHostWithTheReconnectBufferIsWarnedOnceAndNothingIsSentLater(t *testing.T) {
	var out syncBuffer
	b := newBroker(t)
	nc, err := natsgo.Connect(b.url(), natsgo.MaxReconnects(-1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := nats.New(nats.Options{JetStream: js, Stream: "LOG", Subject: "log.records", Consumer: "writer", Emitter: "test@host", Create: true,
		Logger: slog.New(slog.NewTextHandler(&out, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	b.stop()
	eventually(t, "the connection is seen to be away", func() bool { return !nc.IsConnected() })
	for _, id := range []string{"during-1", "during-2"} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		if err := emitID(ctx, svc, id); err == nil {
			t.Fatal("answered during a cut")
		}
		cancel()
	}
	b.start()
	settle(t, nc)
	if n := stored(t, js); n != 1 {
		t.Fatalf("%d messages, want 1", n)
	}
	if n := strings.Count(out.String(), "ReconnectBufSize(-1)"); n != 1 {
		t.Fatalf("%d warnings, want 1:\n%s", n, out.String())
	}
}
