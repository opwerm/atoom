package socket_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
)

// What the calls of a connection that is not accepted get, and how many of them are asked about.

// wordAuth refuses every call with its word, at once, and counts for each connection how often it is asked.
type wordAuth struct {
	word  string
	mu    *sync.Mutex
	asked map[*tls.ConnectionState]int
}

func (a wordAuth) Authenticate(_ context.Context, _ http.Header, st *tls.ConnectionState) (socket.Workload, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked[st]++
	return socket.Workload{}, errors.New(a.word)
}

func TestEveryCallerOfARefusedConnectionIsToldWhy(t *testing.T) {
	for word, codes := range map[string][]connect.Code{
		socket.DetailKeys: {connect.CodeUnavailable},
		"expired":         {connect.CodeUnauthenticated, connect.CodeUnavailable},
	} {
		t.Run(word, func(t *testing.T) {
			auth := wordAuth{word, new(sync.Mutex), map[*tls.ConnectionState]int{}}
			n := serveWith(t, socket.TLSConfig{Authenticator: auth})
			client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](n.dial(t, "ns/name"), "https://"+n.addr+unaryPath)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			call := func() {
				_, err := client.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{}))
				for _, code := range codes {
					if connect.CodeOf(err) == code {
						return
					}
				}
				t.Errorf("%v; want a code of %v", err, codes)
			}
			call() // the others share its connection
			var wg sync.WaitGroup
			for range 40 {
				wg.Go(call)
			}
			wg.Wait()
			auth.mu.Lock()
			defer auth.mu.Unlock()
			for _, asked := range auth.asked {
				if asked > 16 {
					t.Errorf("asked %d times on one connection; want at most 16", asked)
				}
			}
		})
	}
}

// A client that keeps sending after its connection had its last refused call is answered until the connection closes, a
// moment later, and no longer.
func TestAClientThatKeepsSendingAfterTheLastRefusalIsClosed(t *testing.T) {
	asked := new(atomic.Int32)
	var told atomic.Int32
	n := serveWith(t, socket.TLSConfig{
		Authenticator: timedAuth{0, asked}, AcceptTimeout: time.Minute,
		OnRefused: func(socket.Refused) { told.Add(1) },
	})
	p := n.peer(t, 1<<16)
	begin := time.Now()
	for id := uint32(1); !p.closed.Load() && time.Since(begin) < 20*time.Second; id += 2 {
		p.send(request(id, unaryPath, "", 0, nil, true))
		time.Sleep(time.Millisecond)
	}
	if !p.closed.Load() {
		t.Error("the connection is still open")
	}
	if a, b := asked.Load(), told.Load(); a != 16 || b != 16 {
		t.Errorf("%d asked, %d told; want 16", a, b)
	}
}

// A verdict counts also when the client has given the call up: sending calls and resetting them at once does not have more of
// them asked about.
func TestAVerdictCountsForACallThatIsGivenUp(t *testing.T) {
	asked := new(atomic.Int32)
	var told atomic.Int32
	n := serveWith(t, socket.TLSConfig{
		Authenticator: timedAuth{5 * time.Millisecond, asked}, AcceptTimeout: time.Minute,
		OnRefused: func(socket.Refused) { told.Add(1) },
	})
	p := n.peer(t, 1<<16)
	begin := time.Now()
	for id := uint32(1); !p.closed.Load() && time.Since(begin) < 20*time.Second; id += 2 {
		p.send(request(id, unaryPath, "", 0, nil, true))
		time.Sleep(200 * time.Microsecond)
		p.send(h2Frame(typeReset, 0, id, []byte{0, 0, 0, 8}))
	}
	if !p.closed.Load() {
		t.Error("the connection is still open")
	}
	if a, b := asked.Load(), told.Load(); a > 16 || b > 16 {
		t.Errorf("%d asked, %d told; want at most 16", a, b)
	}
}

// panicAuth panics for its first calls, and admits what fakeAuth admits after them.
type panicAuth struct{ asked *atomic.Int32 }

func (a panicAuth) Authenticate(ctx context.Context, h http.Header, st *tls.ConnectionState) (socket.Workload, error) {
	if a.asked.Add(1) <= 20 {
		panic("the authenticator of this test")
	}
	return fakeAuth{}.Authenticate(ctx, h, st)
}

func TestAnAuthenticatorThatPanicsKeepsNoTurn(t *testing.T) {
	asked := new(atomic.Int32)
	n := serveWith(t, socket.TLSConfig{Authenticator: panicAuth{asked}, AcceptTimeout: time.Minute})
	p := n.peer(t, 1<<16)
	for i := range uint32(21) {
		p.send(request(2*i+1, unaryPath, "ns/name", 0, []byte("{}"), true))
	}
	waitFor(t, "the call after the ones that panicked", 20*time.Second, func() bool { return p.ended.Load() == 1 })
}
