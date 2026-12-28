package observe_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/observe"
	"atoom.id/common/refusal"
)

const (
	service = "atoom.test.v1alpha1.EchoService/"
	unary   = "/" + service + "Echo"
	down    = "/" + service + "Down"
	up      = "/" + service + "Up"
	bidi    = "/" + service + "Both"
)

type message = commonv1alpha1.Refusal

// recorder is an observer that keeps a line for each start and each end.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

type startedKey struct{}

func (r *recorder) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

func (r *recorder) Start(ctx context.Context, op observe.Op) (context.Context, func(observe.Outcome)) {
	name := op.Side.String() + " " + strings.TrimPrefix(op.Procedure, service)
	if op.Stream {
		name += " stream"
	}
	r.add("start " + name)
	return context.WithValue(ctx, startedKey{}, op.Procedure), func(o observe.Outcome) {
		r.add(strings.TrimRight("end "+name+" "+o.Result.String()+" "+o.Code+" "+o.Reason, " "))
	}
}

// wait returns the lines, sorted, once there are n of them: a server ends its call on its own goroutine, maybe after the client has
// the answer.
func (r *recorder) wait(t *testing.T, n int) []string {
	t.Helper()
	for range 500 {
		r.mu.Lock()
		if len(r.lines) >= n {
			got := slices.Sorted(slices.Values(r.lines))
			r.lines = nil
			r.mu.Unlock()
			return got
		}
		r.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("want %d lines, have %q", n, r.lines)
	return nil
}

func observed(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{}
	t.Cleanup(observe.Set(r, func() { t.Error("the observer panicked") }))
	return r
}

func want(t *testing.T, got []string, lines ...string) {
	t.Helper()
	slices.Sort(lines)
	if !slices.Equal(got, lines) {
		t.Errorf("observed\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(lines, "\n"))
	}
}

// fail is the error a request asks for: the handlers answer a request with its reason as the word of a refusal.
func fail(ctx context.Context, m *message) error {
	switch m.GetReason() {
	case "":
		return nil
	case "wait":
		<-ctx.Done()
		return ctx.Err()
	case "absent":
		return refusal.New(connect.CodeNotFound, "absent", "")
	case "version":
		return refusal.New(connect.CodeAborted, "version", "")
	default:
		return refusal.New(connect.CodeInternal, m.GetReason(), "")
	}
}

// echo serves the four kinds of call. A handler sees the context of the observer.
func echo(t *testing.T) *http.ServeMux {
	mux := http.NewServeMux()
	started := func(ctx context.Context, procedure string) {
		if v, _ := ctx.Value(startedKey{}).(string); v != "" && "/"+v != procedure {
			t.Errorf("the context of %s is that of %s", procedure, v)
		}
	}
	mux.Handle(unary, connect.NewUnaryHandler(unary, func(ctx context.Context, r *connect.Request[message]) (*connect.Response[message], error) {
		started(ctx, unary)
		if err := fail(ctx, r.Msg); err != nil {
			return nil, err
		}
		return connect.NewResponse(r.Msg), nil
	}, codec.HandlerOptions()...))
	mux.Handle(down, connect.NewServerStreamHandler(down, func(ctx context.Context, r *connect.Request[message], s *connect.ServerStream[message]) error {
		started(ctx, down)
		if err := s.Send(&message{}); err != nil {
			return err
		}
		return fail(ctx, r.Msg)
	}, codec.HandlerOptions()...))
	mux.Handle(up, connect.NewClientStreamHandler(up, func(ctx context.Context, s *connect.ClientStream[message]) (*connect.Response[message], error) {
		last := &message{}
		for s.Receive() {
			last = s.Msg()
		}
		if err := s.Err(); err != nil {
			return nil, err
		}
		if err := fail(ctx, last); err != nil {
			return nil, err
		}
		return connect.NewResponse(last), nil
	}, codec.HandlerOptions()...))
	mux.Handle(bidi, connect.NewBidiStreamHandler(bidi, func(ctx context.Context, s *connect.BidiStream[message, message]) error {
		for {
			m, err := s.Receive()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := fail(ctx, m); err != nil {
				return err
			}
			if err := s.Send(m); err != nil {
				return err
			}
		}
	}, codec.HandlerOptions()...))
	return mux
}

type clients struct {
	unary, down, up, bidi *connect.Client[message, message]
}

// serve serves echo over HTTP/2, which a bidirectional stream needs, and returns a client of each procedure.
func serve(t *testing.T) clients {
	t.Helper()
	s := httptest.NewUnstartedServer(echo(t))
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	c := func(procedure string) *connect.Client[message, message] {
		return connect.NewClient[message, message](s.Client(), s.URL+procedure, call.ClientOptions()...)
	}
	return clients{c(unary), c(down), c(up), c(bidi)}
}

func ctxOf(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func both(name, end string) []string {
	return []string{
		"start client " + name, "end client " + name + " " + end,
		"start server " + name, "end server " + name + " " + end,
	}
}

func TestUnary(t *testing.T) {
	r, c, ctx := observed(t), serve(t), ctxOf(t)
	for _, x := range []struct{ reason, end string }{
		{"", "ok"},
		{"absent", "not_found not_found absent"},
		{"version", "conflict aborted version"},
		{"a word of a peer", "error internal other"},
	} {
		_, _ = c.unary.CallUnary(ctx, connect.NewRequest(&message{Reason: x.reason}))
		want(t, r.wait(t, 4), both("Echo", x.end)...)
	}
}

func TestServerStream(t *testing.T) {
	r, c, ctx := observed(t), serve(t), ctxOf(t)
	for reason, end := range map[string]string{"": "ok", "absent": "not_found not_found absent"} {
		s, err := c.down.CallServerStream(ctx, connect.NewRequest(&message{Reason: reason}))
		if err != nil {
			t.Fatal(err)
		}
		for s.Receive() {
		}
		_ = s.Close()
		want(t, r.wait(t, 4), both("Down stream", end)...)
	}
}

// A stream of a client that is closed before its end is ok, unless its context has ended.
func TestAStreamClosedEarly(t *testing.T) {
	r, c := observed(t), serve(t)
	ctx, cancel := context.WithCancel(ctxOf(t))
	s, err := c.down.CallServerStream(ctx, connect.NewRequest(&message{Reason: "wait"}))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Receive() {
		t.Fatal(s.Err())
	}
	cancel()
	_ = s.Close()
	got := r.wait(t, 4)
	want(t, got, both("Down stream", "error canceled")...)
}

func TestClientStream(t *testing.T) {
	r, c, ctx := observed(t), serve(t), ctxOf(t)
	for reason, end := range map[string]string{"": "ok", "version": "conflict aborted version"} {
		s := c.up.CallClientStream(ctx)
		_ = s.Send(&message{Reason: reason})
		_, _ = s.CloseAndReceive()
		want(t, r.wait(t, 4), both("Up stream", end)...)
	}
}

func TestBidiStream(t *testing.T) {
	r, c, ctx := observed(t), serve(t), ctxOf(t)
	for reason, end := range map[string]string{"": "ok", "absent": "not_found not_found absent"} {
		s := c.bidi.CallBidiStream(ctx)
		if err := s.Send(&message{Reason: reason}); err != nil {
			t.Fatal(err)
		}
		if err := s.CloseRequest(); err != nil {
			t.Fatal(err)
		}
		for {
			if _, err := s.Receive(); err != nil {
				break
			}
		}
		_ = s.CloseResponse()
		want(t, r.wait(t, 4), both("Both stream", end)...)
	}
}

func TestACanceledCall(t *testing.T) {
	r, c := observed(t), serve(t)
	ctx, cancel := context.WithCancel(ctxOf(t))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.unary.CallUnary(ctx, connect.NewRequest(&message{Reason: "wait"}))
	}()
	r.wait(t, 2) // both sides have started
	cancel()
	<-done
	want(t, r.wait(t, 2), "end client Echo error canceled", "end server Echo error canceled")
}

// A call below a silenced context is not observed on the server's side.
func TestSilence(t *testing.T) {
	r := observed(t)
	h := echo(t)
	silent := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		h.ServeHTTP(w, q.WithContext(observe.Silence(q.Context())))
	})
	c := connect.NewClient[message, message](handlerTripper{silent}, "http://x"+unary, call.ClientOptions()...)
	if _, err := c.CallUnary(observe.Silence(ctxOf(t)), connect.NewRequest(&message{})); err != nil {
		t.Fatal(err)
	}
	want(t, r.wait(t, 2), "start client Echo", "end client Echo ok")
}

// panics is an observer that panics where it is told to.
type panics struct {
	inStart bool
	starts  int
	ends    int
}

func (p *panics) Start(ctx context.Context, _ observe.Op) (context.Context, func(observe.Outcome)) {
	p.starts++
	if p.inStart {
		panic("a value nobody repeats")
	}
	return ctx, func(observe.Outcome) {
		p.ends++
		panic("a value nobody repeats")
	}
}

func TestAPanickingObserverIsSwitchedOffAndTheCallGoesOn(t *testing.T) {
	h := echo(t)
	c := connect.NewClient[message, message](handlerTripper{h}, "http://x"+unary, call.ClientOptions()...)
	for _, inStart := range []bool{true, false} {
		p := &panics{inStart: inStart}
		broken := 0
		restore := observe.Set(p, func() { broken++; panic("broken panics too") })
		for range 3 {
			res, err := c.CallUnary(ctxOf(t), connect.NewRequest(&message{Reason: ""}))
			if err != nil || res.Msg == nil {
				t.Fatalf("the call did not go on: %v", err)
			}
		}
		restore()
		// The client starts first and the server then; a panic of Start switches off at once, one of the func at the first end.
		wantStarts, wantEnds := 1, 0
		if !inStart {
			wantStarts, wantEnds = 2, 1
		}
		if broken != 1 || p.starts != wantStarts || p.ends != wantEnds {
			t.Errorf("in Start %v: broken %d, starts %d, ends %d; want 1, %d, %d", inStart, broken, p.starts, p.ends, wantStarts, wantEnds)
		}
	}
}

// carrier is an observer that carries a trace: it keeps what came in and sends a value of its own.
type carrier struct {
	recorder
	panics    bool
	came      []string
	inProcess []bool
}

func (c *carrier) Incoming(ctx context.Context, traceparent string, inProcess bool) context.Context {
	if c.panics {
		panic("a value nobody repeats")
	}
	c.came, c.inProcess = append(c.came, traceparent), append(c.inProcess, inProcess)
	return ctx
}

func (c *carrier) Outgoing(context.Context) string { return "00-from-the-observer" }

// A traceparent goes over the wire only through an observer that carries traces, and reaches a silent server too.
func TestTraceparent(t *testing.T) {
	var header http.Header
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
		echo(t).ServeHTTP(w, r)
	})
	c := connect.NewClient[message, message](handlerTripper{h}, "http://x"+unary, call.ClientOptions()...)
	send := func() {
		req := connect.NewRequest(&message{})
		req.Header().Set("Traceparent", "00-of-an-earlier-call")
		if _, err := c.CallUnary(ctxOf(t), req); err != nil {
			t.Fatal(err)
		}
	}
	observed(t)
	send()
	if observe.Propagates() || header.Get("Traceparent") != "00-of-an-earlier-call" {
		t.Errorf("an observer that carries nothing changed the header: %q", header.Get("Traceparent"))
	}

	p := &carrier{}
	defer observe.Set(p, nil)()
	send()
	if got := header.Get("Traceparent"); got != "00-from-the-observer" || !slices.Equal(p.came, []string{got}) || p.inProcess[0] {
		t.Errorf("sent %q, came %q, in process %v", got, p.came, p.inProcess)
	}
	observe.Incoming(observe.Silence(context.Background()), "00-x")
	if !p.inProcess[len(p.inProcess)-1] {
		t.Error("a silent context is not in this process")
	}

	broken := 0
	defer observe.Set(&carrier{panics: true}, func() { broken++ })()
	send()
	if broken != 1 || observe.Propagates() || observe.Outgoing(context.Background()) != "" {
		t.Errorf("broken %d: a carrier that panics is switched off", broken)
	}
}

func TestTheFuncOfACallCountsOnce(t *testing.T) {
	r := observed(t)
	_, done := observe.Start(context.Background(), observe.Op{Side: observe.Client, Procedure: service + "Echo"})
	done(observe.Outcome{})
	done(observe.Classify("internal", ""))
	want(t, r.wait(t, 2), "start client Echo", "end client Echo ok")
}

func TestAHandlerThatPanicsEndsItsCall(t *testing.T) {
	r := observed(t)
	h := connect.NewUnaryHandler(unary, func(context.Context, *connect.Request[message]) (*connect.Response[message], error) {
		panic("boom")
	}, codec.HandlerOptions()...)
	func() {
		defer func() { _ = recover() }()
		c := connect.NewClient[message, message](handlerTripper{h}, "http://x"+unary)
		_, _ = c.CallUnary(ctxOf(t), connect.NewRequest(&message{}))
	}()
	want(t, r.wait(t, 2), "start server Echo", "end server Echo error internal")
}
