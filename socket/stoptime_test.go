package socket_test

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// The time that running calls get after the stop signal (Config.ShutdownGrace, TLSConfig.ShutdownGrace).

// stopDuringACall serves with b, starts a call whose handler takes for long, ends the context while it runs, and returns how long
// the server took to return and what became of the call.
func stopDuringACall(t *testing.T, b *socket.Bound, to caller, long time.Duration) (took time.Duration, call error) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	h := connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
		close(started)
		select { // not the context of the call: the handler goes on as one that does not look at it
		case <-time.After(long):
		case <-release:
		}
		return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	served, called := make(chan error, 1), make(chan error, 1)
	go func() { served <- b.Serve(ctx, procedure, h) }()
	go func() {
		c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](to.hc, to.base+procedure)
		_, err := c.CallUnary(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{}))
		called <- err
	}()
	select {
	case <-started:
	case err := <-called:
		t.Fatalf("the call ended before its handler ran: %v", err)
	}
	begun := time.Now()
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	took = time.Since(begun)
	return took, <-called
}

// caller is a client of one of the two listeners.
type caller struct {
	hc   *http.Client
	base string
}

func boundUNIX(t *testing.T, grace time.Duration) (*socket.Bound, caller) {
	t.Helper()
	path := filepath.Join(shortDir(t), "s")
	b, err := socket.Listen(socket.Config{Socket: path, ShutdownGrace: grace})
	if err != nil {
		t.Fatal(err)
	}
	return b, caller{socket.Client(path), "http://unix"}
}

func boundTLS(t *testing.T, grace time.Duration) (*socket.Bound, caller) {
	t.Helper()
	ca := sockettest.NewCA(t, "atoom test CA")
	cert, key := ca.ServerFiles(t, "127.0.0.1", "localhost")
	b, err := socket.ListenTLS(socket.TLSConfig{Listener: loopback(t), CertFile: cert, KeyFile: key, Authenticator: fakeAuth{},
		Allow: socket.AllowCaller(admitAll), ShutdownGrace: grace})
	if err != nil {
		t.Fatal(err)
	}
	return b, caller{network{addr: b.Addr().String(), ca: ca}.dial(t, "ns1/writer"), "https://seal.example"}
}

var bothListeners = map[string]func(*testing.T, time.Duration) (*socket.Bound, caller){"unix": boundUNIX, "tls": boundTLS}

func TestAShortShutdownGraceCutsARunningCall(t *testing.T) {
	for name, bound := range bothListeners {
		t.Run(name, func(t *testing.T) {
			b, hc := bound(t, 200*time.Millisecond)
			took, err := stopDuringACall(t, b, hc, time.Minute)
			if took < 200*time.Millisecond || took > 4*time.Second {
				t.Fatalf("the server stopped after %v; want the grace of 200ms", took)
			}
			if err == nil {
				t.Fatal("the call that outran the grace has an answer")
			}
		})
	}
}

// A call of 6 seconds, longer than the 5 seconds of the default, is answered under a longer grace.
func TestALongShutdownGraceLetsARunningCallEndPastFiveSeconds(t *testing.T) {
	for name, bound := range bothListeners {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, hc := bound(t, time.Minute)
			took, err := stopDuringACall(t, b, hc, 6*time.Second)
			if err != nil {
				t.Fatalf("the call was cut after %v: %v", took, err)
			}
		})
	}
}

func TestNoShutdownGraceSetIsFiveSeconds(t *testing.T) {
	for name, bound := range bothListeners {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, hc := bound(t, 0)
			took, err := stopDuringACall(t, b, hc, time.Minute)
			if took < socket.DefaultShutdownGrace || took > socket.DefaultShutdownGrace+4*time.Second || err == nil {
				t.Fatalf("stopped after %v, the call: %v; want 5 seconds and a cut call", took, err)
			}
		})
	}
	if socket.DefaultShutdownGrace != 5*time.Second {
		t.Fatalf("the default is %v", socket.DefaultShutdownGrace)
	}
}

func TestANegativeShutdownGraceIsRefusedBeforeAnythingListens(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	err := socket.Serve(context.Background(), socket.Config{Socket: path, ShutdownGrace: -time.Second}, procedure, http.NotFoundHandler())
	if err == nil || !strings.Contains(err.Error(), "ShutdownGrace") {
		t.Fatalf("Serve: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the socket was made: %v", err)
	}
	ca := sockettest.NewCA(t, "atoom test CA")
	cert, key := ca.ServerFiles(t, "localhost")
	addr := freeAddr(t)
	err = socket.ServeTLS(context.Background(), socket.TLSConfig{Listen: addr, CertFile: cert, KeyFile: key, Authenticator: fakeAuth{},
		Allow: socket.AllowCaller(admitAll), ShutdownGrace: -1}, procedure, http.NotFoundHandler())
	if err == nil || !strings.Contains(err.Error(), "ShutdownGrace") {
		t.Fatalf("ServeTLS: %v", err)
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Fatal("something listens")
	}
}
