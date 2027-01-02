package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
)

// cutFor stops the server for d and starts it again.
func (b *broker) cutFor(d time.Duration) {
	b.stop()
	time.Sleep(d)
	b.start()
}

func TestEveryEmitThroughAShortCutEndsWellAndItsMessageIsThereOnce(t *testing.T) {
	b := newBroker(t)
	svc, nc, js := driver(t, b.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Uint64
	var cut atomic.Bool
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; !cut.Load() || n%50 != 0; n++ {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				err := emitID(ctx, svc, strconv.Itoa(w)+"-"+strconv.Itoa(n))
				cancel()
				if err != nil {
					t.Errorf("worker %d, message %d: %v", w, n, err)
					return
				}
				sent.Add(1)
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	b.cutFor(time.Second)
	eventually(t, "connected again", nc.IsConnected)
	cut.Store(true)
	wg.Wait()
	settle(t, nc)
	// Each id is one message: the stream holds as many as there are ids that were answered.
	if n, want := stored(t, js), sent.Load()+1; n != want {
		t.Fatalf("%d messages in the stream, want %d", n, want)
	}
}

func TestAnEmitCanceledDuringACutEndsAtOnceAndLeavesNothing(t *testing.T) {
	b := newBroker(t)
	svc, nc, js := driver(t, b.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	b.stop()
	eventually(t, "the connection is seen to be away", func() bool { return !nc.IsConnected() })
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- emitID(ctx, svc, "canceled") }()
	time.Sleep(700 * time.Millisecond) // in the pauses
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the emit did not end with its context")
	}
	b.start()
	settle(t, nc)
	if n := stored(t, js); n != 1 {
		t.Fatalf("%d messages in the stream, want 1", n)
	}
	t.Logf("goroutines before the emit %d, after the reconnect %d", before, runtime.NumGoroutine())
}

func TestAnEmitWithoutADeadlineIsRefusedAfterTheDriversBound(t *testing.T) {
	b := newBroker(t)
	svc, nc, _ := driver(t, b.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	b.stop()
	eventually(t, "the connection is seen to be away", func() bool { return !nc.IsConnected() })
	start := time.Now()
	err := emitID(context.Background(), svc, "unbounded")
	var ce *connect.Error
	if d := time.Since(start); !errors.As(err, &ce) || ce.Code() != connect.CodeUnavailable || d < 4*time.Second || d > 8*time.Second {
		t.Fatalf("%v after %s, want unavailable after about 5 s", err, d)
	}
	if reason, _ := refusal.Reason(err); reason != "engine" {
		t.Fatalf("reason %q, want engine", reason)
	}
}

func TestFailingEmitsAreLoggedOnceAndSoIsTheFirstThatWorksAgain(t *testing.T) {
	var out syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	b := newBroker(t)
	svc, nc, _ := driver(t, b.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	b.stop()
	eventually(t, "the connection is seen to be away", func() bool { return !nc.IsConnected() })
	for _, id := range []string{"secret-1", "secret-2", "secret-3"} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		if err := emitID(ctx, svc, id); err == nil {
			t.Fatal("answered during a cut")
		}
		cancel()
	}
	b.start()
	eventually(t, "connected again", nc.IsConnected)
	for _, id := range []string{"after-1", "after-2"} {
		if err := emitID(context.Background(), svc, id); err != nil {
			t.Fatal(err)
		}
	}
	got := out.String()
	if strings.Count(got, `msg="NATS failed"`) != 1 || strings.Count(got, `msg="NATS works again"`) != 1 {
		t.Fatalf("want one line of each:\n%s", got)
	}
	for _, not := range []string{"secret-", "payload", "127.0.0.1", "ReconnectBufSize"} {
		if strings.Contains(got, not) {
			t.Fatalf("%q is in the log:\n%s", not, got)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// relay stands between the driver and the server: it keeps what the driver sent, can keep back what the server answers, and can cut
// the connections.
type relay struct {
	l     net.Listener
	to    string
	mu    sync.Mutex
	sent  syncBuffer
	conns []net.Conn
	held  chan struct{} // closed when the answers may pass
}

func newRelay(t *testing.T, to string) *relay {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{l: l, to: to, held: make(chan struct{})}
	close(r.held)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", r.to)
			if err != nil {
				_ = c.Close()
				continue
			}
			r.mu.Lock()
			r.conns = append(r.conns, c, s)
			r.mu.Unlock()
			go func() { _, _ = io.Copy(io.MultiWriter(&r.sent, s), c); _ = s.Close() }()
			go func() {
				buf := make([]byte, 32*1024)
				for {
					n, err := s.Read(buf)
					r.mu.Lock()
					held := r.held
					r.mu.Unlock()
					<-held
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				_ = c.Close()
			}()
		}
	}()
	t.Cleanup(func() { _ = l.Close(); r.pass(); r.cut() })
	return r
}

func (r *relay) url() string { return "nats://" + r.l.Addr().String() }

func (r *relay) hold() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = make(chan struct{})
}

func (r *relay) pass() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.held:
	default:
		close(r.held)
	}
}

func (r *relay) cut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		_ = c.Close()
	}
	r.conns = nil
}

// publishes is how many times the driver sent the message of the id.
func (r *relay) publishes(id string) int {
	return strings.Count(r.sent.String(), "Nats-Msg-Id: "+id+"\r\n")
}

func TestAfterAnEmitWhosePublishWasUnderWayEndedNothingMoreIsSent(t *testing.T) {
	b := newBroker(t)
	r := newRelay(t, strings.TrimPrefix(b.url(), "nats://"))
	svc, nc, js := driver(t, r.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	r.hold()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := emitID(ctx, svc, "under-way"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	sent := r.publishes("under-way")
	r.cut()
	r.pass()
	eventually(t, "the connection is seen to be lost", func() bool { return nc.Stats().Reconnects > 0 })
	settle(t, nc)
	if now := r.publishes("under-way"); sent != 1 || now != 1 {
		t.Fatalf("sent %d times when the emit ended and %d times later, want 1 and 1", sent, now)
	}
	// It had left: it is stored, though the caller was not told so.
	if n := stored(t, js); n != 2 {
		t.Fatalf("%d messages, want 2", n)
	}
}

func TestAnEmitWhosePublishLostItsAnswerIsMadeAgainUnderTheSameID(t *testing.T) {
	b := newBroker(t)
	r := newRelay(t, strings.TrimPrefix(b.url(), "nats://"))
	svc, nc, js := driver(t, r.url())
	if err := emitID(context.Background(), svc, "before"); err != nil {
		t.Fatal(err)
	}
	r.hold()
	done := make(chan error)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		done <- emitID(ctx, svc, "lost-answer")
	}()
	eventually(t, "published", func() bool { return r.publishes("lost-answer") == 1 })
	r.cut()
	r.pass()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	settle(t, nc)
	if n, p := stored(t, js), r.publishes("lost-answer"); n != 2 || p != 2 {
		t.Fatalf("%d messages and %d publishes, want 2 and 2", n, p)
	}
}
