package socket_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// How a connection gets one of the places of the connections not accepted, and how long it keeps it.

// call makes one call of limitsHandler.
func (n network) call(hc *http.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](hc, "https://"+n.addr+unaryPath)
	_, err := c.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{FieldPath: "1"}))
	return err
}

func TestANewcomerWaitsForAPlace(t *testing.T) {
	const hold = time.Second
	// Cleanup, not defer: the old values come back after the server has stopped.
	t.Cleanup(socket.SetPlaceLimits(hold, time.Minute))
	n := serveTLS(t, socket.TLSConfig{MaxUnaccepted: 2, AcceptTimeout: time.Minute})
	begin := time.Now() // before the first connection has its place
	first := n.from(t, "127.0.0.1")
	second := n.from(t, "127.0.0.1")
	newcomer := n.from(t, "127.0.0.1")
	// Nothing but the time passes, and the newcomer gets the place of the oldest, once that one had it for the whole time.
	_ = newcomer.SetDeadline(time.Now().Add(30 * time.Second))
	n.secured(t, newcomer, "h2")
	if waited := time.Since(begin); waited < hold {
		t.Errorf("a connection was closed before it had its place for the whole time: after %v", waited)
	}
	if !closedWithin(first, 5*time.Second) {
		t.Error("the oldest connection was kept")
	}
	if closedWithin(second, 100*time.Millisecond) {
		t.Error("a second connection was closed for one newcomer")
	}
}

func TestAPlaceThatIsFreedIsTaken(t *testing.T) {
	t.Cleanup(socket.SetPlaceLimits(time.Hour, time.Minute))
	n := serveTLS(t, socket.TLSConfig{MaxUnaccepted: 1, AcceptTimeout: -1})
	first := n.from(t, "127.0.0.1")
	newcomer := n.from(t, "127.0.0.1")
	time.Sleep(200 * time.Millisecond)
	_ = first.Close()
	_ = newcomer.SetDeadline(time.Now().Add(5 * time.Second))
	n.secured(t, newcomer, "h2")
}

// A connection keeps its place while a call of it is being checked, however long it had it.
func TestAConnectionWhoseCallIsCheckedKeepsItsPlace(t *testing.T) {
	t.Cleanup(socket.SetPlaceLimits(100*time.Millisecond, time.Minute))
	asked := new(atomic.Int32)
	n := serveWith(t, socket.TLSConfig{MaxUnaccepted: 1, Authenticator: timedAuth{time.Second, asked}})
	var wg sync.WaitGroup
	for i := range 2 {
		hc := n.dial(t, "ns/name")
		wg.Go(func() {
			if err := n.call(hc); err != nil {
				t.Errorf("client %d: %v", i, err)
			}
		})
		// The second client comes when the call of the first is being checked, for longer than a place is held.
		waitFor(t, "the authenticator asked", 20*time.Second, func() bool { return asked.Load() > 0 })
	}
	wg.Wait()
}

// A check that ends lets a waiting newcomer have the place at once, also a check that refused: nothing else changes then.
func TestANewcomerGetsThePlaceWhenACheckEnds(t *testing.T) {
	t.Cleanup(socket.SetPlaceLimits(100*time.Millisecond, time.Minute))
	asked := new(atomic.Int32)
	n := serveWith(t, socket.TLSConfig{MaxUnaccepted: 1, AcceptTimeout: time.Minute, Authenticator: timedAuth{2 * time.Second, asked}})
	p := n.peer(t, 1<<16)
	p.write(t, request(1, unaryPath, "", 0, []byte("{}"), true)) // no token: refused
	waitFor(t, "the authenticator asked", 20*time.Second, func() bool { return asked.Load() > 0 })
	newcomer := n.from(t, "127.0.0.1")
	// Far less than the minute after which the first connection would end by itself.
	_ = newcomer.SetDeadline(time.Now().Add(20 * time.Second))
	n.secured(t, newcomer, "h2")
}

// The test depends on time: the handshake and the head of the call have to arrive within the 3 s of the accept time.
func TestTheTimeOfACheckDoesNotCountAgainstTheTimeToBeAccepted(t *testing.T) {
	n := serveWith(t, socket.TLSConfig{AcceptTimeout: 3 * time.Second, Authenticator: timedAuth{5 * time.Second, new(atomic.Int32)}})
	if err := n.call(n.dial(t, "ns/name")); err != nil {
		t.Errorf("a call whose check outlasts the time to be accepted: %v", err)
	}
}

func TestACheckAddsNoMoreThanItsAllowance(t *testing.T) {
	t.Cleanup(socket.SetPlaceLimits(time.Minute, time.Second))
	release := make(chan struct{})
	n := serveWith(t, socket.TLSConfig{AcceptTimeout: time.Second, Authenticator: heldAuth{release}})
	t.Cleanup(func() { close(release) }) // before the server is stopped
	begin := time.Now()
	if err := n.call(n.dial(t, "ns/name")); err == nil {
		t.Error("the call was answered")
	}
	// The check never ends here, so only the allowance ends the connection; the client itself gives up after 30 s.
	if took := time.Since(begin); took > 20*time.Second {
		t.Errorf("the connection was closed after %v; want about 2 s", took)
	}
}

// heldAuth is fakeAuth that answers only once it is released.
type heldAuth struct{ release chan struct{} }

func (a heldAuth) Authenticate(ctx context.Context, h http.Header, st *tls.ConnectionState) (socket.Workload, error) {
	<-a.release
	return fakeAuth{}.Authenticate(ctx, h, st)
}

// As many clients as the places and the line hold connect at the same moment: each gets its turn, and none is closed for another.
func TestManyClientsAtOnceAllSucceed(t *testing.T) {
	const places = 4
	n := serveWith(t, socket.TLSConfig{MaxUnaccepted: places, Authenticator: timedAuth{100 * time.Millisecond, new(atomic.Int32)}})
	var wg sync.WaitGroup
	for range 9 * places {
		hc := n.dial(t, "ns/name")
		wg.Go(func() {
			if err := n.call(hc); err != nil {
				t.Errorf("%v", err)
			}
		})
	}
	wg.Wait()
}

func TestAListenerThatWaitsForAPlaceStops(t *testing.T) {
	t.Cleanup(socket.SetPlaceLimits(time.Hour, time.Minute))
	ca := sockettest.NewCA(t, "atoom test CA")
	cfg := socket.TLSConfig{Listen: "127.0.0.1:0", Authenticator: fakeAuth{}, Allow: socket.AllowCaller(admitAll), MaxUnaccepted: 2, AcceptTimeout: -1}
	cfg.CertFile, cfg.KeyFile = ca.ServerFiles(t, "127.0.0.1")
	b, err := socket.ListenTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, "/", limitsHandler(nil)) }()
	n := network{addr: b.Addr().String(), ca: ca}
	conns := make([]net.Conn, 4)
	for i := range conns {
		conns[i] = n.from(t, "127.0.0.1")
	}
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the listener did not stop")
	}
	// The one that waited for a place is closed too.
	if !closedWithin(conns[2], 5*time.Second) {
		t.Error("the connection that waited for a place was kept")
	}
}
