package service_test

// What the driver does when an address, a connection or an answer is not as it should be.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	"atoom.id/socket/sockettest"
)

// stall is an address that takes connections and never says a word.
func stall(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

// relay passes connections on to a target. freeze makes the connections of now silent, without closing them; new ones work.
type relay struct {
	addr   string
	mu     sync.Mutex
	frozen []*atomic.Bool
	conns  []net.Conn
	dials  atomic.Int32
}

func newRelay(t *testing.T, target string) *relay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{addr: ln.Addr().String()}
	pass := func(dst, src net.Conn, off *atomic.Bool) {
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if err != nil {
				_ = dst.Close()
				return
			}
			if !off.Load() {
				_, _ = dst.Write(b[:n])
			}
		}
	}
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				_ = a.Close()
				continue
			}
			off := &atomic.Bool{}
			r.dials.Add(1)
			r.mu.Lock()
			r.frozen = append(r.frozen, off)
			r.conns = append(r.conns, a, b)
			r.mu.Unlock()
			go pass(a, b, off)
			go pass(b, a, off)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		r.cut()
	})
	return r
}

func (r *relay) freeze() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.frozen {
		f.Store(true)
	}
}

// cut closes the connections of now.
func (r *relay) cut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		_ = c.Close()
	}
}

// gate is a relay that can hold back what passes and pass it on later, as a stalled host or network does: while mu is held for
// writing, nothing passes.
type gate struct {
	addr string
	mu   sync.RWMutex
}

func newGate(t *testing.T, target string) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{addr: ln.Addr().String()}
	var mu sync.Mutex
	var conns []net.Conn
	pass := func(dst, src net.Conn) {
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if err != nil {
				_ = dst.Close()
				return
			}
			g.mu.RLock()
			_, _ = dst.Write(b[:n])
			g.mu.RUnlock()
		}
	}
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				_ = a.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, a, b)
			mu.Unlock()
			go pass(a, b)
			go pass(b, a)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return g
}

// journal is a log that a test reads.
type journal struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (j *journal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.b.Write(p)
}

func (j *journal) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.b.String()
}

func (j *journal) logger() *slog.Logger { return slog.New(slog.NewTextHandler(j, nil)) }

// within is one encrypt with a deadline.
func within(t *testing.T, c keyv1alpha1connect.KeyStoreServiceClient, d time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	_, err := encrypt(ctx, c, 1, "key")
	return err
}

func TestAShortDeadlineStillReachesTheNextAddress(t *testing.T) {
	p := newPKI(t)
	good := serve(t, p, newFake())
	o := options(p, both, stall(t), good.addr)
	o.TryTimeout = time.Second
	_, c := start(t, o)
	// The deadline is shorter than a try, so the first address gets its share of it and no more.
	for i := range 3 {
		if err := within(t, c, 900*time.Millisecond); err != nil {
			t.Errorf("call %d: %v", i, err)
		}
	}
}

func TestAnAddressThatUsedUpItsTimeIsLeft(t *testing.T) {
	p := newPKI(t)
	o := options(p, both, stall(t), down)
	o.TryTimeout = 200 * time.Millisecond
	svc, c := start(t, o)
	if err := within(t, c, time.Minute); err == nil {
		t.Fatal("no address serves, and the call succeeded")
	}
	// No other address answered, and still the next caller does not start with the silent one.
	if n := svc.Current(); n != 1 {
		t.Errorf("the address in use is %d", n)
	}
}

func TestTheAddressInUseGoesSilent(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	first := serve(t, p, f)
	good := serve(t, p, &fake{keys: f.keys})
	r := newRelay(t, first.addr)
	o := options(p, both, r.addr, good.addr)
	o.TryTimeout = time.Second
	svc, c := start(t, o)
	if err := svc.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.freeze()
	for i := range 3 {
		if err := within(t, c, 900*time.Millisecond); err != nil {
			t.Errorf("call %d: %v", i, err)
		}
	}
}

func TestADeadConnectionIsLeft(t *testing.T) {
	p := newPKI(t)
	s := serve(t, p, newFake())
	r := newRelay(t, s.addr)
	_, c := start(t, options(p, both, r.addr))
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	r.freeze()
	// The calls that are out together on the dead connection lose it when its ping is not answered, and each is sent once more.
	var wg sync.WaitGroup
	for i := range service.DefaultMaxCalls {
		wg.Go(func() {
			if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
				t.Errorf("call %d on the dead connection: %v", i, err)
			}
		})
	}
	wg.Wait()
	for i := range 3 {
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Errorf("call %d after the connection died: %v", i, err)
		}
	}
	// The dead one, and at most one for each call that waited: they dial before there is a new connection to share, and each dial
	// that the transport began goes on. The calls after them dial nothing.
	if n := r.dials.Load(); n < 2 || n > 1+service.DefaultMaxCalls {
		t.Errorf("%d connections made", n)
	}
}

func TestASlowCallDoesNotDropAConnectionThatAnswers(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	r := newRelay(t, s.addr)
	o := options(p, both, r.addr)
	o.TryTimeout = time.Second
	_, c := start(t, o)
	var first atomic.Bool
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.setFault(func(_ http.ResponseWriter, req *http.Request) bool {
		if !first.CompareAndSwap(false, true) {
			return false
		}
		_, _ = io.Copy(io.Discard, req.Body)
		select {
		case <-req.Context().Done():
		case <-release:
		}
		return true
	})
	var slow error
	var wg sync.WaitGroup
	wg.Go(func() { _, slow = encrypt(t.Context(), c, 1, "key") })
	waiting(t, "the slow call", func() bool { return f.out.Load() == 1 })
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	wantRefusal(t, "the slow call", slow, connect.CodeUnavailable, "store")
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	if n := r.dials.Load(); n != 1 {
		t.Errorf("%d connections made", n)
	}
}

// slow answers each request after d.
func slow(d time.Duration) func(http.ResponseWriter, *http.Request) bool {
	return func(_ http.ResponseWriter, r *http.Request) bool {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
		}
		return false
	}
}

// A try that a caller's short deadline cut says nothing of the address: the address in use stays.
func TestAShortTryLeavesTheAddress(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	first := serve(t, p, f)
	second := serve(t, p, &fake{keys: f.keys})
	for name, tc := range map[string]struct {
		first, second, deadline time.Duration
		callers                 int
	}{
		"both slow, nothing answers": {200 * time.Millisecond, 200 * time.Millisecond, 50 * time.Millisecond, 20},
		"the second answers":         {time.Second, 0, 600 * time.Millisecond, 1},
	} {
		f.setFault(slow(tc.first))
		second.setFault(slow(tc.second))
		svc, c := start(t, options(p, both, first.addr, second.addr))
		// One call first: what is left of the deadline for the second address is little for a connection that is not yet made.
		_ = within(t, c, tc.deadline)
		var wg sync.WaitGroup
		for range tc.callers {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				_, err := encrypt(ctx, c, 1, "key")
				if answered := err == nil; answered != (tc.second == 0) {
					t.Errorf("%s: %v", name, err)
				}
			})
		}
		wg.Wait()
		if n := svc.Current(); n != 0 {
			t.Errorf("%s: the address in use moved to %d", name, n)
		}
	}
}

// A silent connection is replaced under callers with a usual deadline, shorter than the time of a try, and no call fails.
func TestASilentConnectionIsReplacedUnderADeadline(t *testing.T) {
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
		if within(t, c, 1500*time.Millisecond) != nil {
			failed++
		}
	}
	if failed > 0 || r.dials.Load() != 2 {
		t.Errorf("%d of 3 calls failed, %d connections made", failed, r.dials.Load())
	}
}

// A connection without TLS is asked with a ping when it says nothing, and left when it does not answer.
func TestASilentConnectionIsFoundByAPing(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	srv := httptest.NewUnstartedServer(f.handler())
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &protocols
	srv.Start()
	t.Cleanup(srv.Close)
	r := newRelay(t, strings.TrimPrefix(srv.URL, "http://"))
	o := options(p, both, "http://"+r.addr)
	o.TryTimeout = 300 * time.Millisecond
	_, c := start(t, o)
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Fatal(err)
	}
	r.freeze()
	// No call is out: only the pings can find that the connection is dead. They take two times the time of a try.
	time.Sleep(1500 * time.Millisecond)
	if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
		t.Errorf("the first call after the silence: %v", err)
	}
}

func TestAnAnswerThatIsNotAServiceTakesTheNextAddress(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	bad := serve(t, p, &fake{keys: f.keys})
	good := serve(t, p, f)
	status := func(code int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(code); return true }
	}
	for name, fault := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"canceled": answer(connect.CodeCanceled, ""),
		"a reset stream": func(_ http.ResponseWriter, r *http.Request) bool {
			_, _ = io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		},
		"404 of a proxy": status(http.StatusNotFound),
		"500 of a proxy": status(http.StatusInternalServerError),
	} {
		bad.setFault(fault)
		_, c := start(t, options(p, both, bad.addr, good.addr))
		if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAWrongCertificateAndAnAddressThatIsDown(t *testing.T) {
	p := newPKI(t)
	wrong := serve(t, p, newFake())
	wrong.cert.Store(certificate(t, sockettest.NewCA(t, "another CA")))
	for name, tc := range map[string]struct {
		order []string
		at    int // the place of the wrong certificate in the list
	}{
		"tls, down": {[]string{wrong.addr, down}, 0},
		"down, tls": {[]string{down, wrong.addr}, 1},
	} {
		var log journal
		o := options(p, both, tc.order...)
		o.Logger = log.logger()
		svc, err := service.New(o)
		if err != nil {
			t.Fatal(err)
		}
		err = svc.Check(t.Context())
		svc.Close()
		// The one that is down may come back: this is an outage, not a wrong setting.
		if !errors.Is(err, service.ErrUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
		lines := log.String()
		if !strings.Contains(lines, "address="+strconv.Itoa(tc.at)+" cause=tls") {
			t.Errorf("%s: no line names the address with the wrong certificate: %s", name, lines)
		}
		if strings.Contains(lines, "127.0.0.1") {
			t.Errorf("%s: a line holds an address: %s", name, lines)
		}
	}
}

func TestAServicesWordThatIsNotAWordIsNotRepeated(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	var log journal
	o := options(p, both, s.addr)
	o.Logger = log.logger()
	_, c := start(t, o)
	f.setFault(answer(connect.CodePermissionDenied, "Not A Word 8842"))
	_, err := encrypt(t.Context(), c, 1, "key")
	wantRefusal(t, "refused", err, connect.CodePermissionDenied, "denied")
	if lines := log.String(); !strings.Contains(lines, "the key service failed") || strings.Contains(lines, "8842") {
		t.Errorf("the journal: %s", lines)
	}
}

// reply answers every call with one message, and with extra octets of a field that the message does not have.
func reply(t *testing.T, m proto.Message, extra int) func(http.ResponseWriter, *http.Request) bool {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if extra > 0 {
		b = protowire.AppendTag(b, 1000, protowire.BytesType)
		b = protowire.AppendBytes(b, make([]byte, extra))
	}
	return func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
		return true
	}
}

func TestTheEnvelopeHasTheLengthOfTheBlock(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	_, c := start(t, options(p, both, s.addr))
	// An envelope of a 32-octet data key is 66 octets.
	for length, taken := range map[int]bool{33: false, 65: false, 66: true, 67: false} {
		f.setFault(reply(t, &sealv1alpha1.SealResponse{Envelope: bytes.Repeat([]byte("x"), length)}, 0))
		_, err := c.GenerateDataKey(t.Context(), connect.NewRequest(&keyv1alpha1.GenerateDataKeyRequest{Purpose: "root", Context: ec(1), Spec: "AES-256"}))
		if (err == nil) != taken {
			t.Errorf("%d octets: %v", length, err)
		}
	}
}

func TestTheLimitsOfAValue(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	_, c := start(t, options(p, both, s.addr))
	ctx := t.Context()

	for _, n := range []int{0, 4097} {
		_, err := encrypt(ctx, c, 1, strings.Repeat("k", n))
		wantRefusal(t, strconv.Itoa(n)+" octets of plaintext", err, connect.CodeInvalidArgument, "plaintext")
	}
	for _, n := range []int{0, 8<<10 + 1} {
		_, err := decrypt(ctx, c, 1, make([]byte, n))
		wantRefusal(t, strconv.Itoa(n)+" octets of blob", err, connect.CodeInvalidArgument, "blob")
	}
	if n := s.calls.Load(); n != 0 {
		t.Errorf("the service was asked %d times", n)
	}

	blob, err := encrypt(ctx, c, 1, strings.Repeat("k", 4096))
	if err != nil {
		t.Fatal(err)
	}
	for name, plaintexts := range map[string][][]byte{
		"an empty plaintext": {{}}, "a plaintext too long": {make([]byte, 4097)},
		"more plaintexts than items": {[]byte("key"), []byte("key")}, "no plaintext at all": nil,
	} {
		f.setFault(reply(t, &sealv1alpha1.OpenResponse{Plaintexts: plaintexts}, 0))
		_, err := decrypt(ctx, c, 1, blob)
		wantRefusal(t, name, err, connect.CodeInternal, "store")
	}
	answer := &sealv1alpha1.OpenResponse{Plaintexts: [][]byte{[]byte("key")}}
	f.setFault(reply(t, answer, 1000))
	if got, err := decrypt(ctx, c, 1, blob); err != nil || got != "key" {
		t.Fatalf("a field that is not known: %q %v", got, err)
	}
	f.setFault(reply(t, answer, 2<<20))
	if _, err := decrypt(ctx, c, 1, blob); err == nil {
		t.Error("an answer of 2 MiB was read")
	}
}

// batch opens a good blob in one gathered call with a blob that the service answers with poison.
func batch(t *testing.T, poison error) (sizes []int, good, bad error) {
	t.Helper()
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	decls := []purpose.Declaration{rootDecl("root", purpose.Encrypt, purpose.Decrypt), rootDecl("other", purpose.Encrypt, purpose.Decrypt)}
	o := options(p, decls, s.addr)
	o.MaxCalls = 1
	o.TryTimeout = 30 * time.Second
	svc, c := start(t, o)
	svc.SetSleep(func(context.Context, time.Duration) error { return nil })
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	// The service refuses the items of the scope "other" alone.
	f.setRights(func(op, _, scope string) error {
		if op == "open" && scope == "other" {
			return poison
		}
		return nil
	})
	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = decrypt(t.Context(), c, 1, blob) })
	waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
	wg.Go(func() { _, good = decrypt(t.Context(), c, 1, blob) })
	wg.Go(func() {
		_, bad = c.Decrypt(t.Context(), connect.NewRequest(&keyv1alpha1.DecryptRequest{Purpose: "other", Context: ec(1), Blob: blob}))
	})
	waiting(t, "two in the queue", func() bool { return svc.Pending() == 2 })
	close(hold)
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.batches[1:]), good, bad
}

func TestAnAnswerAboutOneItemStaysWithIt(t *testing.T) {
	for name, poison := range map[string]error{
		"rule":              refusal.New(connect.CodePermissionDenied, "rule", ""),
		"a word of its own": refusal.New(connect.CodePermissionDenied, "not_yours", ""),
		"unavailable wrap":  refusal.New(connect.CodeUnavailable, "wrap", ""),
		"unavailable stale": refusal.New(connect.CodeUnavailable, "stale", ""),
		"internal wrap":     refusal.New(connect.CodeInternal, "wrap", ""),
		"a purpose it lost": refusal.New(connect.CodeInvalidArgument, "purpose", "items.purpose"),
	} {
		sizes, good, bad := batch(t, poison)
		if good != nil || bad == nil {
			t.Errorf("%s: the good open: %v; the other: %v; calls of %v", name, good, bad, sizes)
		}
	}
}

func TestAnAnswerAboutTheCallIsNotAskedInHalves(t *testing.T) {
	// The store of the service is away: the gathered call is the one call.
	for name, poison := range map[string]error{
		"store":                        refusal.New(connect.CodeUnavailable, "store", ""),
		"unavailable without a reason": refusal.New(connect.CodeUnavailable, "", ""),
	} {
		sizes, good, bad := batch(t, poison)
		if good == nil || bad == nil || len(sizes) != 1 {
			t.Errorf("%s: %v, %v, calls of %v", name, good, bad, sizes)
		}
	}
	for name, poison := range map[string]error{
		"locked":          refusal.New(connect.CodeUnavailable, "key", ""),
		"busy":            refusal.New(connect.CodeResourceExhausted, "busy", ""),
		"unauthenticated": refusal.New(connect.CodeUnauthenticated, "", ""),
		"too late":        refusal.New(connect.CodeDeadlineExceeded, "", ""),
	} {
		sizes, good, bad := batch(t, poison)
		if good == nil || bad == nil || slices.Contains(sizes, 1) {
			t.Errorf("%s: %v, %v, calls of %v", name, good, bad, sizes)
		}
	}
}

// held is a driver with one call out that the service does not answer until release is called.
func held(t *testing.T) (svc *service.Service, c keyv1alpha1connect.KeyStoreServiceClient, blob []byte, release func()) {
	t.Helper()
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.MaxCalls = 1
	o.TryTimeout = time.Minute
	svc, c = start(t, o)
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = decrypt(t.Context(), c, 1, blob) })
	waiting(t, "the first call", func() bool { return f.out.Load() == 1 })
	release = sync.OnceFunc(func() { close(hold); wg.Wait() })
	t.Cleanup(release)
	return svc, c, blob, release
}

func TestCallersThatAreGoneLeaveNothing(t *testing.T) {
	svc, c, blob, _ := held(t)
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	for range 500 {
		wg.Go(func() { _, _ = decrypt(ctx, c, 1, blob) })
	}
	waiting(t, "the queue", func() bool { return svc.Pending() == 500 })
	cancel()
	wg.Wait()
	waiting(t, "an empty queue", func() bool { return svc.Pending() == 0 })
	// The goroutines of the callers end; what the driver itself started is no more than one drain for each call that may be out.
	waiting(t, "no goroutine left behind", func() bool { return runtime.NumGoroutine()-before <= 20 })
}

func TestTheQueueHasAnEnd(t *testing.T) {
	svc, c, blob, release := held(t)
	const most = 1024
	var wg sync.WaitGroup
	var failed atomic.Int32
	for range most {
		wg.Go(func() {
			if _, err := decrypt(t.Context(), c, 1, blob); err != nil {
				failed.Add(1)
			}
		})
	}
	waiting(t, "a full queue", func() bool { return svc.Pending() == most })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := decrypt(ctx, c, 1, blob)
	wantRefusal(t, "one more", err, connect.CodeResourceExhausted, "busy")
	release()
	wg.Wait()
	if n := failed.Load(); n != 0 {
		t.Errorf("%d of those that waited failed", n)
	}
}

func TestSealsKeepToTheMostCalls(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.MaxCalls = 1
	o.TryTimeout = time.Minute
	_, c := start(t, o)
	hold := make(chan struct{})
	f.setFault(func(http.ResponseWriter, *http.Request) bool { <-hold; return false })
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := encrypt(t.Context(), c, 1, "key"); err != nil {
				t.Error(err)
			}
		})
	}
	waiting(t, "the first call", func() bool { return f.calls.Load() == 1 })
	time.Sleep(300 * time.Millisecond) // the others would have arrived
	if n := f.calls.Load(); n != 1 {
		t.Errorf("%d calls at once, the most is 1", n)
	}
	close(hold)
	wg.Wait()
}

func TestAWaitAfterTooManyHoldsNoSlot(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	o := options(p, both, s.addr)
	o.MaxCalls = 1
	svc, c := start(t, o)
	blob, err := encrypt(t.Context(), c, 1, "key")
	if err != nil {
		t.Fatal(err)
	}
	asleep, wake := make(chan struct{}, 8), make(chan struct{})
	svc.SetSleep(func(ctx context.Context, _ time.Duration) error {
		asleep <- struct{}{}
		select {
		case <-wake:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	var refused atomic.Bool
	f.setFault(func(w http.ResponseWriter, _ *http.Request) bool {
		if !refused.CompareAndSwap(false, true) {
			return false
		}
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
	var wg sync.WaitGroup
	var first error
	wg.Go(func() { _, first = decrypt(t.Context(), c, 1, blob) })
	<-asleep
	if n := svc.Slots(); n != 0 {
		t.Errorf("%d slots are held while the driver waits", n)
	}
	// A caller that cannot wait that long is told at once, with the time.
	before := f.calls.Load()
	for name, call := range map[string]func(context.Context) error{
		"encrypt": func(ctx context.Context) error { _, err := encrypt(ctx, c, 1, "key"); return err },
		"decrypt": func(ctx context.Context) error { _, err := decrypt(ctx, c, 1, blob); return err },
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err := call(ctx)
		cancel()
		wantRefusal(t, name, err, connect.CodeResourceExhausted, "busy")
		var ce *connect.Error
		if !errors.As(err, &ce) {
			t.Fatalf("%s: %v", name, err)
		}
		if n, err := strconv.Atoi(ce.Meta().Get("Retry-After")); err != nil || n < 15 || n > 20 {
			t.Errorf("%s: Retry-After %q", name, ce.Meta().Get("Retry-After"))
		}
	}
	if n := f.calls.Load(); n != before {
		t.Errorf("the service was asked %d times before its time", n-before)
	}
	close(wake)
	wg.Wait()
	if first != nil {
		t.Errorf("the caller that waited: %v", first)
	}
}
