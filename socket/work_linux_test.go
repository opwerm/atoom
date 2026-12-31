package socket_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// What a connection with no admitted call is examined for and read for, and the connections that wait for their calls to end.

// timedAuth is fakeAuth that takes a time, and counts how often it is asked.
type timedAuth struct {
	takes time.Duration
	asked *atomic.Int32
}

func (a timedAuth) Authenticate(ctx context.Context, h http.Header, st *tls.ConnectionState) (socket.Workload, error) {
	a.asked.Add(1)
	time.Sleep(a.takes)
	return fakeAuth{}.Authenticate(ctx, h, st)
}

// serveWith serves limitsHandler with an authenticator of the caller's choice.
func serveWith(t *testing.T, cfg socket.TLSConfig) network {
	t.Helper()
	ca := sockettest.NewCA(t, "atoom test CA")
	cfg.CertFile, cfg.KeyFile = ca.ServerFiles(t, "127.0.0.1", "localhost")
	if cfg.Authenticator == nil {
		cfg.Authenticator = fakeAuth{}
	}
	cfg.Allow = socket.AllowCaller(admitAll)
	if cfg.Listener == nil {
		cfg.Listen = "127.0.0.1:0"
	}
	b, err := socket.ListenTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serveBound(t, b, limitsHandler(nil))
	return network{addr: b.Addr().String(), ca: ca}
}

// The first calls of a client, sent together before it knows anything of the server, all succeed.
func TestTheFirstCallsOfAClientAllSucceed(t *testing.T) {
	for _, c := range []struct {
		name  string
		calls int
		size  int
		token string
	}{
		{"100 calls", 100, 0, "ns/name"},
		{"one upload of 8 MiB", 1, 8 << 20, "ns/name"},
		{"50 uploads of 1 MiB", 50, 1 << 20, "ns/name"},
		{"100 calls with tokens of 16 KiB", 100, 0, "ns/" + strings.Repeat("a", 16<<10)},
	} {
		for _, takes := range []time.Duration{0, 300 * time.Millisecond} {
			t.Run(c.name+", an authenticator of "+takes.String(), func(t *testing.T) {
				n := serveWith(t, socket.TLSConfig{Authenticator: timedAuth{takes, new(atomic.Int32)}, ReadMaxBytes: 16 << 20})
				client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](
					n.dial(t, c.token), "https://"+n.addr+unaryPath)
				body := strings.Repeat("a", c.size)
				var wg sync.WaitGroup
				for range c.calls {
					wg.Go(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						defer cancel()
						r := &commonv1alpha1.Refusal{Reason: body, FieldPath: "1"}
						if _, err := client.CallUnary(ctx, connect.NewRequest(r)); err != nil {
							t.Errorf("%v", err)
						}
					})
				}
				wg.Wait()
			})
		}
	}
}

func TestAFirstUploadOverHTTP1Arrives(t *testing.T) {
	n := serveWith(t, socket.TLSConfig{Authenticator: timedAuth{300 * time.Millisecond, new(atomic.Int32)}, ReadMaxBytes: 16 << 20})
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: poolOf(t, n.ca), MinVersion: tls.VersionTLS13},
	}}
	defer hc.CloseIdleConnections()
	body := `{"fieldPath":"1","reason":"` + strings.Repeat("a", 8<<20) + `"}`
	r, err := http.NewRequest(http.MethodPost, "https://"+n.addr+unaryPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer ns/name")
	res, err := hc.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
}

func TestAtMostSixteenCallsOfAConnectionNotAcceptedAreAskedAbout(t *testing.T) {
	var refused atomic.Int32
	auth := timedAuth{200 * time.Millisecond, new(atomic.Int32)}
	n := serveWith(t, socket.TLSConfig{Authenticator: auth, OnRefused: func(socket.Refused) { refused.Add(1) }})
	p := n.peer(t, 0)
	var frames []byte
	for i := range 100 {
		frames = append(frames, request(uint32(2*i+1), unaryPath, "", 0, []byte("{}"), true)...)
	}
	p.write(t, frames)
	waitFor(t, "the connection closed", 8*time.Second, p.closed.Load)
	if a, r := auth.asked.Load(), refused.Load(); a != 16 || r != 16 {
		t.Errorf("asked %d times, %d refusals told; want 16 and 16", a, r)
	}
}

// counting counts what is read of its connections.
type counting struct {
	net.Listener
	read *atomic.Int64
}

func (l counting) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return countedConn{c, l.read}, nil
}

type countedConn struct {
	net.Conn
	read *atomic.Int64
}

func (c countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// sendLater writes b without waiting for it to be taken.
func (p *peer) sendLater(t *testing.T, b []byte) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.send(b)
	}()
	t.Cleanup(func() {
		_ = p.c.Close()
		<-done
	})
}

func TestAConnectionNotAcceptedIsReadNoFurtherThan256KiB(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	read := new(atomic.Int64)
	n := serveWith(t, socket.TLSConfig{Listener: counting{ln, read}, AcceptTimeout: 2 * time.Second})
	p := n.peer(t, 0)
	// More is sent than a connection not accepted is read of.
	var frames []byte
	for range 256 {
		frames = append(frames, h2Frame(0xfa, 0, 0, make([]byte, largestFrame))...)
	}
	p.sendLater(t, frames)
	time.Sleep(time.Second)
	if got := read.Load(); got > 256<<10 || got < 200<<10 {
		t.Errorf("%d bytes read; want close to 256 KiB and no more", got)
	}
	waitFor(t, "the paused connection closed", 5*time.Second, p.closed.Load)
}

func TestARefusedUploadOverHTTP1Ends(t *testing.T) {
	t.Cleanup(socket.SetRefusalTimeout(time.Second))
	n := serveWith(t, socket.TLSConfig{AcceptTimeout: -1})
	c, err := tls.Dial("tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	go func() {
		_, _ = io.WriteString(c, "POST "+unaryPath+" HTTP/1.1\r\nHost: a\r\nContent-Type: application/json\r\nContent-Length: 4194304\r\n\r\n")
		_, _ = c.Write(make([]byte, 4<<20))
	}()
	if !closedWithin(c, 10*time.Second) {
		t.Error("the connection was kept")
	}
}

// An incomplete request ends with its connection.
func TestAnIncompleteRequestEndsWithItsConnection(t *testing.T) {
	t.Cleanup(socket.SetIdleTimeout(2 * time.Second))
	n := serveWith(t, socket.TLSConfig{AcceptTimeout: time.Second})
	for _, c := range []struct {
		name     string
		accepted bool
	}{{"not accepted", false}, {"accepted", true}} {
		p := n.peer(t, 1<<16)
		id := uint32(1)
		if c.accepted {
			p.write(t, request(id, unaryPath, "ns/name", 0, []byte("{}"), true))
			waitFor(t, "the accepted call", 5*time.Second, func() bool { return p.ended.Load() == 1 })
			id += 2
		}
		p.write(t, h2Frame(typeHeaders, 0, id, literal([]byte{0x83, 0x87}, ":path", unaryPath)))
		for end := time.Now().Add(10 * time.Second); !p.closed.Load(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: the connection was kept", c.name)
			}
			p.send(h2Frame(typeContinuation, 0, id, literal(nil, "x-a", "b")))
		}
	}
}

// slowLog is a log that takes no line about a refused call until it is released.
type slowLog struct {
	slog.Handler
	held    *atomic.Int32
	release chan struct{}
}

func (l slowLog) Enabled(context.Context, slog.Level) bool { return true }

func (l slowLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "call refused" {
		l.held.Add(1)
		<-l.release
	}
	return nil
}

// refusedCalls is what a client sends: the preface, and 20 calls with no token.
func refusedCalls() []byte {
	b := append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), h2Frame(typeSettings, 0, 0, nil)...)
	for i := range 20 {
		b = append(b, request(uint32(2*i+1), unaryPath, "", 0, []byte("{}"), true)...)
	}
	return b
}

// many makes 40 connections that each send refusedCalls, and closes them at the end of the test.
func (n network) many(t *testing.T) {
	t.Helper()
	cfg := &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13, ServerName: "127.0.0.1"}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c, err := (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp", n.addr)
			if err != nil {
				return // it waits in the queue of the system
			}
			t.Cleanup(func() { _ = c.Close() })
			_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = c.Write(refusedCalls())
		})
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
}

func TestClosedConnectionsCountUntilTheirCallsReturn(t *testing.T) {
	const places = 4
	// A place is soon taken back, so that the connections of many get one after the other while the calls of the earlier ones run.
	t.Cleanup(socket.SetPlaceLimits(100*time.Millisecond, time.Minute))
	log := slowLog{held: new(atomic.Int32), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(log.release) }) }
	n := serveWith(t, socket.TLSConfig{MaxUnaccepted: places, Logger: slog.New(log)})
	t.Cleanup(release) // before the server is stopped
	n.many(t)
	// Wait until no more calls begin, for many times the hold of a place.
	held := log.held.Load()
	for since := time.Now(); time.Since(since) < 3*time.Second; time.Sleep(50 * time.Millisecond) {
		if now := log.held.Load(); now != held {
			held, since = now, time.Now()
		}
	}
	// The places, as many that are leaving, and the one Accept already waited for.
	if least, most := int32(places*16), int32((2*places+1)*16); held < least || held > most {
		t.Errorf("%d calls run at once; want between %d and %d", held, least, most)
	}
	release()
	// It takes connections again. A call may still lose its place to the ones that wait, as a place is held so briefly here.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](n.dial(t, "ns/name"), "https://"+n.addr+unaryPath)
	for {
		_, err := client.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{}))
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("a call afterwards: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAListenerThatWaitsStillStops(t *testing.T) {
	log := slowLog{held: new(atomic.Int32), release: make(chan struct{})}
	defer close(log.release)
	ca := sockettest.NewCA(t, "atoom test CA")
	cfg := socket.TLSConfig{Listen: "127.0.0.1:0", Authenticator: fakeAuth{}, Allow: socket.AllowCaller(admitAll), MaxUnaccepted: 2, Logger: slog.New(log)}
	cfg.CertFile, cfg.KeyFile = ca.ServerFiles(t, "127.0.0.1")
	b, err := socket.ListenTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, "/", limitsHandler(nil)) }()
	network{addr: b.Addr().String(), ca: ca}.many(t)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the listener did not stop")
	}
}

// readyAuth is fakeAuth that has its keys only from a time on, and waits for them as long as the call lasts.
type readyAuth struct{ ready <-chan struct{} }

func (a readyAuth) Authenticate(ctx context.Context, h http.Header, st *tls.ConnectionState) (socket.Workload, error) {
	select {
	case <-a.ready:
		return fakeAuth{}.Authenticate(ctx, h, st)
	case <-ctx.Done():
		return socket.Workload{}, errors.New(socket.DetailKeys)
	}
}

// accepted counts the connections of a listener.
type accepted struct {
	net.Listener
	n *atomic.Int32
}

func (l accepted) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

// A client with a short deadline gives call after call up while the authenticator waits for its keys. Its connection is not ended
// for that, and its calls succeed once the keys are there. The accept time still ends such a connection, but not within this test.
func TestCallsThatTheClientGaveUpDoNotCountAgainstAConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := new(atomic.Int32)
	ready := make(chan struct{})
	n := serveWith(t, socket.TLSConfig{Listener: accepted{ln, conns}, AcceptTimeout: time.Minute, Authenticator: readyAuth{ready}})
	client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](n.dial(t, "ns/name"), "https://"+n.addr+unaryPath)
	timer := time.AfterFunc(3*time.Second, func() { close(ready) })
	defer timer.Stop()
	begin := time.Now()
	for calls := 1; ; calls++ {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_, err := client.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{}))
		cancel()
		if err == nil {
			t.Logf("call %d succeeded after %v, %d connections", calls, time.Since(begin), conns.Load())
			break
		}
		if time.Since(begin) > 30*time.Second {
			t.Fatalf("%d calls in %v, none succeeded, %d connections: %v", calls, time.Since(begin), conns.Load(), err)
		}
	}
	if got := conns.Load(); got != 1 {
		t.Errorf("%d connections; want 1", got)
	}
}

// A call that waits because as many are examined as may be at once gets the room of one that its client gives up.
func TestACallThatWaitsGetsTheRoomOfOneGivenUp(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns, asked := new(atomic.Int32), new(atomic.Int32)
	ready := make(chan struct{})
	auth := countedAuth{readyAuth{ready}, asked}
	n := serveWith(t, socket.TLSConfig{Listener: accepted{ln, conns}, AcceptTimeout: time.Minute, Authenticator: auth})
	client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](n.dial(t, "ns/name"), "https://"+n.addr+unaryPath)
	given, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := func(ctx context.Context) error {
		_, err := client.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{}))
		return err
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := range 16 {
		wg.Go(func() { _ = call(given) })
		if i == 0 { // the others share its connection
			waitFor(t, "the first call asked about", 20*time.Second, func() bool { return asked.Load() == 1 })
		}
	}
	waitFor(t, "16 calls asked about", 20*time.Second, func() bool { return asked.Load() == 16 })
	last := make(chan error, 1)
	go func() { last <- call(ctx) }()
	time.Sleep(500 * time.Millisecond)
	if got := asked.Load(); got != 16 {
		t.Errorf("%d calls asked about at once; want 16", got)
	}
	giveUp()
	waitFor(t, "the waiting call asked about", 20*time.Second, func() bool { return asked.Load() == 17 })
	close(ready)
	if err := <-last; err != nil {
		t.Errorf("the call that waited: %v", err)
	}
	if got := conns.Load(); got != 1 {
		t.Errorf("%d connections; want 1", got)
	}
}

// countedAuth counts how often it is asked.
type countedAuth struct {
	socket.Authenticator
	asked *atomic.Int32
}

func (a countedAuth) Authenticate(ctx context.Context, h http.Header, st *tls.ConnectionState) (socket.Workload, error) {
	a.asked.Add(1)
	return a.Authenticator.Authenticate(ctx, h, st)
}
