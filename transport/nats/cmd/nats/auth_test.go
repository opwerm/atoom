package main

// The program keeps trying when the server refuses its login: a token that is late is right at a later try.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// eventually waits up to ten seconds for ok.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("not within ten seconds: %s", what)
		}
	}
}

func TestALoginRefusedForAWhileDoesNotCloseTheConnection(t *testing.T) {
	// The server of internal/natstest, made here because the token it asks for changes while it runs.
	opts := &server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, JetStream: true, StoreDir: t.TempDir(),
		Authorization: "first-token", NoLog: true, NoSigs: true}
	srv, err := server.NewServer(opts.Clone())
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("the server did not come up")
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	write := func(token string) {
		t.Helper()
		if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("first-token")

	refused := make(chan struct{}, 1000)
	// The program's options, with short pauses and a count of the refusals.
	copts := append(connOptions("", tokenFile, "", io.Discard),
		natsgo.ReconnectWait(20*time.Millisecond), natsgo.ReconnectJitter(0, 0),
		natsgo.ErrorHandler(func(_ *natsgo.Conn, _ *natsgo.Subscription, err error) {
			if errors.Is(err, natsgo.ErrAuthorization) {
				select {
				case refused <- struct{}{}:
				default:
				}
			}
		}))
	nc, err := natsgo.Connect(srv.ClientURL(), copts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)

	// The server takes another token; the file still holds the old one.
	next := opts.Clone()
	next.Authorization = "second-token"
	if err := srv.ReloadOptions(next); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 5; n++ {
		select {
		case <-refused:
		case <-time.After(10 * time.Second):
			t.Fatalf("%d refusals, and no more: closed for good: %v", n, nc.IsClosed())
		}
	}
	write("second-token")
	eventually(t, "connected again", nc.IsConnected)

	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "LOG", Subjects: []string{"log.records"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, "log.records", []byte("after the new token")); err != nil {
		t.Fatal(err)
	}
}
