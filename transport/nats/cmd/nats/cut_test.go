package main

// A cut of the connection: an Emit that ended without a good answer leaves nothing behind that is sent later.

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats-server/v2/server"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	transportv1alpha1 "atoom.id/transport/gen/atoom/transport/v1alpha1"
	"atoom.id/transport/nats"
)

// broker is a NATS server that a test stops and starts again on the same port and store.
type broker struct {
	t    *testing.T
	opts server.Options
	srv  *server.Server
}

func newBroker(t *testing.T) *broker {
	t.Helper()
	b := &broker{t: t, opts: server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, JetStream: true, StoreDir: t.TempDir(),
		NoLog: true, NoSigs: true}}
	b.start()
	b.opts.Port = b.srv.Addr().(*net.TCPAddr).Port
	t.Cleanup(b.stop)
	return b
}

func (b *broker) url() string { return "nats://127.0.0.1:" + strconv.Itoa(b.opts.Port) }

func (b *broker) start() {
	b.t.Helper()
	srv, err := server.NewServer(b.opts.Clone())
	if err != nil {
		b.t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		b.t.Fatal("the server did not come up")
	}
	b.srv = srv
}

func (b *broker) stop() { b.srv.Shutdown(); b.srv.WaitForShutdown() }

// driver is the driver over a connection with the program's options to url, with its stream made.
func driver(t *testing.T, url string) (*nats.Service, *natsgo.Conn, jetstream.JetStream) {
	t.Helper()
	nc, err := natsgo.Connect(url, connOptions("", "", "", io.Discard)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := nats.New(nats.Options{JetStream: js, Stream: "LOG", Subject: "log.records", Consumer: "writer", Emitter: "test@host", Create: true})
	if err != nil {
		t.Fatal(err)
	}
	return svc, nc, js
}

func emitID(ctx context.Context, svc *nats.Service, id string) error {
	_, err := svc.Emit(ctx, connect.NewRequest(&transportv1alpha1.EmitRequest{
		Message: &transportv1alpha1.Message{Id: id, Payload: []byte("payload")}}))
	return err
}

// stored is the number of messages in the stream.
func stored(t *testing.T, js jetstream.JetStream) uint64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := js.Stream(ctx, "LOG")
	if err != nil {
		t.Fatal(err)
	}
	return s.CachedInfo().State.Msgs
}

// settle gives what a connection might still hold the time to reach the server: a round trip, and a little more.
func settle(t *testing.T, nc *natsgo.Conn) {
	t.Helper()
	eventually(t, "connected again", nc.IsConnected)
	if err := nc.FlushTimeout(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
}

func TestAnEmitThatEndedDuringACutIsNotStoredAfterTheReconnect(t *testing.T) {
	b := newBroker(t)
	svc, nc, js := driver(t, b.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	b.stop()
	eventually(t, "the connection is seen to be away", func() bool { return !nc.IsConnected() })
	for _, id := range []string{"during-1", "during-2", "during-3"} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start := time.Now()
		err := emitID(ctx, svc, id)
		cancel()
		if err == nil || time.Since(start) > 2*time.Second {
			t.Fatalf("%s: %v after %s", id, err, time.Since(start))
		}
		t.Logf("%s: %v", id, err)
	}
	b.start()
	settle(t, nc)
	if n := stored(t, js); n != 1 {
		t.Fatalf("%d messages in the stream after the reconnect, want the 1 from before the cut", n)
	}
}
