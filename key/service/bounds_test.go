package service_test

// What a caller and the process pay when an address is silent, slow or away.

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	"atoom.id/socket"
)

func TestASilentAddressKeepsNoConnection(t *testing.T) {
	t.Parallel()
	p := newPKI(t)
	good := serve(t, p, newFake())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var open, all atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			open.Add(1)
			all.Add(1)
			go func() { _, _ = io.Copy(io.Discard, c); open.Add(-1); _ = c.Close() }()
		}
	}()
	o := options(p, both, ln.Addr().String(), good.addr)
	o.TryTimeout = 500 * time.Millisecond // a dial takes a second at most
	svc, c := start(t, o)
	// The tries are too short to leave the address, so each call dials it. A call has little time left for the other one: whether
	// all of them are answered is not what this test is about.
	answered := 0
	for range 8 {
		if within(t, c, 400*time.Millisecond) == nil {
			answered++
		}
	}
	if answered == 0 {
		t.Fatal("no call was answered")
	}
	if svc.Current() != 0 {
		t.Fatal("the silent address was left: this test says nothing")
	}
	if all.Load() == 0 {
		t.Fatal("the silent address was not dialled")
	}
	// Each dial ends at socket.DefaultDialTimeout.
	for end := time.Now().Add(socket.DefaultDialTimeout + 10*time.Second); open.Load() != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections to the silent address are still open", open.Load())
		}
	}
}

// The way to the service stands still for longer than a ping waits, and goes on: the calls that are out are sent once more.
func TestAShortStallFailsNoCall(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	g := newGate(t, s.addr)
	_, c := start(t, options(p, both, g.addr))
	if err := within(t, c, time.Minute); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	time.AfterFunc(1300*time.Millisecond, g.mu.Unlock)
	var wg sync.WaitGroup
	var failed atomic.Int32
	for range 8 {
		wg.Go(func() {
			if within(t, c, time.Minute) != nil {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	if n := failed.Load(); n != 0 {
		t.Errorf("%d of 8 calls failed", n)
	}
}

// A lost connection is answered with one more try, not with tries for as long as the caller has time.
func TestALostConnectionIsAskedOnceMore(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	r, other := newRelay(t, s.addr), newRelay(t, s.addr)
	var log journal
	o := options(p, both, r.addr, other.addr)
	o.Logger = log.logger()
	_, c := start(t, o)
	f.setFault(func(_ http.ResponseWriter, req *http.Request) bool {
		// The one that the caller is on is cut last: it goes on to the next as soon as it sees it.
		other.cut()
		r.cut()
		<-req.Context().Done()
		return true
	})
	before := f.calls.Load()
	wantRefusal(t, "every connection is cut", within(t, c, time.Minute), connect.CodeUnavailable, "store")
	// The first address twice, and the other one once.
	if n := f.calls.Load() - before; n != 3 {
		t.Errorf("the service was asked %d times: %s", n, log.String())
	}
}

// nameServer is the name server that a test puts in the place of the machine's.
var nameServer atomic.Pointer[string]

// The resolver is set once, before any test: a lookup may outlive the test that started it, so a test cannot put the old one back.
func init() {
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		if own := nameServer.Load(); own != nil {
			network, address = "udp", *own
		}
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}}
}

// A name that takes long to look up, as with a dead first name server, is reached: the dial has longer than a try.
func TestANameThatTakesLongToLookUp(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	// A name server that does not hear a question the first time: the resolver asks again after 5 s.
	go func() {
		b, asked := make([]byte, 1500), map[string]int{}
		for {
			n, from, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			end := 12
			for end < n && b[end] != 0 {
				end += int(b[end]) + 1
			}
			end += 5 // the root label, the type and the class
			if end > n {
				continue
			}
			question := string(b[12:end])
			if asked[question]++; asked[question]%2 == 1 {
				continue
			}
			answer := append([]byte{b[0], b[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, question...)
			if question[len(question)-3] == 1 { // an A record: 127.0.0.1
				answer[7] = 1
				answer = append(answer, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
			}
			_, _ = pc.WriteTo(answer, from)
		}
	}()
	address := pc.LocalAddr().String()
	nameServer.Store(&address)
	t.Cleanup(func() { nameServer.Store(nil) })
	p := newPKI(t)
	s := serve(t, p, newFake())
	_, port, err := net.SplitHostPort(s.addr)
	if err != nil {
		t.Fatal(err)
	}
	o := options(p, both, "seal.key.example:"+port)
	o.ServerName = "127.0.0.1"
	_, c := start(t, o)
	// The first call may end before the name is found; the dial goes on, and a later call has its connection.
	failed := 0
	for range 3 {
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			failed++
		}
	}
	if failed > 1 {
		t.Errorf("%d of 3 calls failed", failed)
	}
}

// Of three addresses the first cannot serve and says so at once, and the second needs more than half of the caller's time.
func TestTheSecondOfThreeAddresses(t *testing.T) {
	for name, fault := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"refused": nil,
		"locked":  answer(connect.CodeUnavailable, "key"),
	} {
		p := newPKI(t)
		f := newFake()
		a := serve(t, p, &fake{keys: f.keys})
		b := serve(t, p, f)
		unused := serve(t, p, &fake{keys: f.keys})
		b.setFault(slow(1400 * time.Millisecond))
		unused.setFault(slow(1400 * time.Millisecond))
		first := a.addr
		if fault == nil {
			first = down
		}
		a.setFault(fault)
		svc, c := start(t, options(p, both, first, b.addr, unused.addr))
		for i := range 3 {
			if err := within(t, c, 2400*time.Millisecond); err != nil {
				t.Errorf("first %s, call %d: %v", name, i, err)
			}
		}
		if n := svc.Current(); n != 1 {
			t.Errorf("first %s: the address in use is %d", name, n)
		}
	}
}

// A 502 of what stands in between is an answer, however long it took: the address is not left as silent.
func TestASlow502IsNotSilence(t *testing.T) {
	p := newPKI(t)
	a, b := serve(t, p, newFake()), serve(t, p, newFake())
	a.setFault(func(w http.ResponseWriter, _ *http.Request) bool {
		time.Sleep(600 * time.Millisecond)
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	b.setFault(answer(connect.CodeUnavailable, "store"))
	svc, c := start(t, options(p, both, a.addr, b.addr))
	wantRefusal(t, "neither serves", within(t, c, time.Minute), connect.CodeUnavailable, "store")
	if n := svc.Current(); n != 0 {
		t.Errorf("the address in use moved to %d", n)
	}
}

func TestAnIdleClientClosesItsConnection(t *testing.T) {
	restore := service.SetIdle(200 * time.Millisecond)
	defer restore()
	p := newPKI(t)
	s := serve(t, p, newFake())
	r := newRelay(t, s.addr)
	_, c := start(t, options(p, both, r.addr))
	for range 2 {
		if err := within(t, c, time.Minute); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
	if n := r.dials.Load(); n != 2 {
		t.Errorf("%d connections made: an idle one was kept", n)
	}
}

// A service that fails on one item gives up its request: the others of the gathered call are asked for on their own.
func TestAResetStreamIsAskedInHalves(t *testing.T) {
	sizes, good, bad := batch(t, errReset)
	if good != nil || bad == nil {
		t.Errorf("the good open: %v; the other: %v; calls of %v", good, bad, sizes)
	}
}

// A server with a low read limit says resource_exhausted of a request over it, as it does of "too many": the driver knows the read
// limit by the words. The words here are the ones that connect-go and the listener of package socket answer with.
func TestARequestOverTheReadLimitHoldsNobody(t *testing.T) {
	// connectLimit is a server with the read limit of connect-go.
	connectLimit := func(t *testing.T, retryAfter string) string {
		_, h := sealv1alpha1connect.NewSealServiceHandler(newFake(), connect.WithReadMaxBytes(8))
		return "http://" + loopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			h.ServeHTTP(w, r)
		}))
	}
	// listenerLimit is a server on the listener of package socket, with its read limit.
	listenerLimit := func(t *testing.T) string {
		dir, err := os.MkdirTemp("", "limit") // a short path: a UNIX socket's is limited
		if err != nil {
			t.Fatal(err)
		}
		path := dir + "/s"
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		route, h := sealv1alpha1connect.NewSealServiceHandler(newFake())
		go func() { done <- socket.Serve(ctx, socket.Config{Socket: path, ReadMaxBytes: 8}, route, h) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
			_ = os.RemoveAll(dir)
		})
		waiting(t, "the socket", func() bool { _, err := os.Stat(path); return err == nil })
		return "unix:" + path
	}
	for name, tc := range map[string]struct {
		address string
		code    connect.Code
		reason  string
	}{
		"connect-go":               {connectLimit(t, ""), connect.CodeFailedPrecondition, "store"},
		"the listener of socket":   {listenerLimit(t), connect.CodeFailedPrecondition, "store"},
		"a time is named, as well": {connectLimit(t, "90"), connect.CodeResourceExhausted, "busy"},
	} {
		p := newPKI(t)
		o := options(p, both, tc.address)
		o.CAFile, o.TokenFile = "", ""
		_, c := start(t, o)
		_, err := encrypt(t.Context(), c, 1, "key")
		wantRefusal(t, name, err, tc.code, tc.reason)
	}
}

// Other words about something larger are "too many".
func TestOtherWordsOfSomethingLargerAreTooMany(t *testing.T) {
	sizes, good, bad := batch(t, connect.NewError(connect.CodeResourceExhausted, errors.New("the rate of requests is larger than your quota")))
	wantRefusal(t, "a quota", bad, connect.CodeResourceExhausted, "busy")
	if good == nil || slices.Contains(sizes, 1) {
		t.Errorf("the good open: %v; calls of %v", good, sizes)
	}
}

// A time that the service names to another caller holds the second try of a lost connection too.
func TestTheSecondTryWaitsForANamedTime(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	r := newRelay(t, s.addr)
	_, c := start(t, options(p, both, r.addr))
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen int
	var named, next time.Time
	told := make(chan struct{})
	f.setFault(func(w http.ResponseWriter, req *http.Request) bool {
		mu.Lock()
		seen++
		n := seen
		if n == 3 {
			next = time.Now()
		}
		mu.Unlock()
		switch n {
		case 1: // the connection of the first caller is lost after the second one was told to wait
			<-told
			time.Sleep(200 * time.Millisecond)
			r.cut()
			<-req.Context().Done()
			return true
		case 2:
			mu.Lock()
			named = time.Now()
			mu.Unlock()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			close(told)
			return true
		}
		return false
	})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := within(t, c, time.Minute); err != nil {
				t.Error(err)
			}
		})
		waiting(t, "the first call", func() bool { mu.Lock(); defer mu.Unlock(); return seen >= 1 })
	}
	wg.Wait()
	if d := next.Sub(named); d < 900*time.Millisecond {
		t.Errorf("sent again %v after a time of 1 s was named", d)
	}
}

// What has been answered is not sent again.
func TestAnAnswerWithStatus200IsNotSentTwice(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	_, c := start(t, options(p, both, s.addr))
	for i, contentType := range []string{"text/html", "application/json"} {
		f.setFault(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write([]byte("{}"))
			return true
		})
		if err := within(t, c, time.Minute); err == nil {
			t.Errorf("%s: taken", contentType)
		}
		if n := f.calls.Load(); n != int32(i+1) {
			t.Errorf("%s: %d calls so far", contentType, n)
		}
	}
}

// Without TLS a new connection has no handshake that waits out a stall: the wait for a ping is the time of a try.
func TestAStallWithoutTLSFailsNoCall(t *testing.T) {
	p := newPKI(t)
	g := newGate(t, loopback(t, newFake().handler()))
	o := options(p, both, "http://"+g.addr)
	o.CAFile = ""
	_, c := start(t, o)
	if err := within(t, c, time.Minute); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	time.AfterFunc(3*time.Second, g.mu.Unlock)
	var wg sync.WaitGroup
	var failed atomic.Int32
	for range 8 {
		wg.Go(func() {
			if within(t, c, time.Minute) != nil {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	if n := failed.Load(); n != 0 {
		t.Errorf("%d of 8 calls failed", n)
	}
}

// loopback serves a handler on a loopback address without TLS, and returns the address.
func loopback(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := &http.Server{Handler: h, Protocols: new(http.Protocols), ReadHeaderTimeout: 10 * time.Second}
	srv.Protocols.SetUnencryptedHTTP2(true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// Every caller has a deadline too short to say anything of the connection: the pings find that it is dead.
func TestOnlyShortCallersGetOffADeadConnection(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	r := newRelay(t, s.addr)
	_, c := start(t, options(p, both, r.addr))
	if err := within(t, c, time.Minute); err != nil {
		t.Fatal(err)
	}
	r.freeze()
	began := time.Now()
	for within(t, c, 60*time.Millisecond) != nil {
		if time.Since(began) > 5*time.Second {
			t.Fatal("callers with short deadlines do not get off the dead connection")
		}
	}
}

// A caller that leaves by cancelling, not by a deadline, is no other case.
func TestCancelledCallersGetOffADeadConnection(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	r := newRelay(t, s.addr)
	_, c := start(t, options(p, both, r.addr))
	if err := within(t, c, time.Minute); err != nil {
		t.Fatal(err)
	}
	r.freeze()
	failed := 0
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		stop := time.AfterFunc(1500*time.Millisecond, cancel)
		if _, err := encrypt(ctx, c, 1, "key"); err != nil {
			failed++
		}
		stop.Stop()
		cancel()
	}
	if failed > 1 {
		t.Errorf("%d of 3 calls failed", failed)
	}
}

func TestASlowServiceBehindTwoAddresses(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	a := serve(t, p, f)
	b := serve(t, p, &fake{keys: f.keys})
	a.setFault(slow(1400 * time.Millisecond))
	b.setFault(slow(1400 * time.Millisecond))
	_, c := start(t, options(p, both, a.addr, b.addr))
	for i := range 3 {
		if err := within(t, c, 2400*time.Millisecond); err != nil {
			t.Errorf("call %d: %v", i, err)
		}
	}
}

// The first address is silent and the other one slow: the first call has not the time for both, and the next one goes to the other.
func TestTheCallAfterASilentAddressGoesToTheOtherOne(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	good := serve(t, p, f)
	good.setFault(slow(700 * time.Millisecond))
	svc, c := start(t, options(p, both, stall(t), good.addr))
	if err := within(t, c, 1200*time.Millisecond); err == nil {
		t.Fatal("the first call had the time for both addresses: this test says nothing")
	}
	if n := svc.Current(); n != 1 {
		t.Fatalf("the address in use is %d", n)
	}
	if err := within(t, c, 1200*time.Millisecond); err != nil {
		t.Errorf("the next call: %v", err)
	}
}

// Open is all or none. When the answer about one item comes from another address than the one in use, the halves are asked there.
func TestAnItemsAnswerBehindAnAddressThatCannotServe(t *testing.T) {
	for name, first := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"502 of a proxy": func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusBadGateway); return true },
		"locked":         answer(connect.CodeUnavailable, "key"),
	} {
		p := newPKI(t)
		f := newFake()
		a := serve(t, p, &fake{keys: f.keys})
		b := serve(t, p, f)
		decls := []purpose.Declaration{rootDecl("root", purpose.Encrypt, purpose.Decrypt), rootDecl("other", purpose.Encrypt, purpose.Decrypt)}
		o := options(p, decls, a.addr, b.addr)
		o.MaxCalls = 1
		o.TryTimeout = 30 * time.Second
		svc, c := start(t, o)
		blob, err := encrypt(t.Context(), c, 1, "key")
		if err != nil {
			t.Fatal(err)
		}
		rule := func(op, _, scope string) error {
			if op == "open" && scope == "other" {
				return refusal.New(connect.CodeUnavailable, "wrap", "")
			}
			return nil
		}
		a.setRights(rule)
		f.setRights(rule)
		hold := make(chan struct{})
		a.mu.Lock()
		a.hold = hold
		a.mu.Unlock()
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = decrypt(t.Context(), c, 1, blob) })
		waiting(t, "the first call", func() bool { return a.out.Load() == 1 })
		var good, bad error
		wg.Go(func() { _, good = decrypt(t.Context(), c, 1, blob) })
		wg.Go(func() {
			_, bad = c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "other", Context: ec(1), Blob: blob}))
		})
		waiting(t, "two in the queue", func() bool { return svc.Pending() == 2 })
		a.setFault(first)
		before := a.calls.Load()
		close(hold)
		wg.Wait()
		if good != nil || bad == nil {
			t.Errorf("%s: the good open: %v; the other: %v", name, good, bad)
		}
		// The gathered call, and the half that the other address does not serve either: a half starts at the address that answered.
		if n := a.calls.Load() - before; n != 2 {
			t.Errorf("%s: the first address was asked %d times", name, n)
		}
	}
}

func TestTheDriverAsksForNoCompression(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	var asked atomic.Value
	f.setFault(func(_ http.ResponseWriter, r *http.Request) bool {
		asked.Store(r.Header.Get("Accept-Encoding"))
		return false
	})
	_, c := start(t, options(p, both, s.addr))
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	if v, _ := asked.Load().(string); v != "" && v != "identity" {
		t.Errorf("the driver takes a compressed answer: %q", v)
	}
}
