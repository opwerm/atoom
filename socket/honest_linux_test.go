package socket_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
)

func (n network) ask(t *testing.T, path string) *connect.Client[commonv1alpha1.Refusal, commonv1alpha1.Refusal] {
	t.Helper()
	return connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](n.dial(t, "ns/name"), "https://"+n.addr+path,
		connect.WithReadMaxBytes(8<<20))
}

// A client may send 100 calls before it knows how many the server takes: 50 uploads at once succeed on a new client and on one
// that has called before.
func TestManyUploadsAtOnceArrive(t *testing.T) {
	n := limitsTLS(t, socket.TLSConfig{}, nil)
	body := string(make([]byte, 200<<10))
	for _, warm := range []bool{false, true} {
		c := n.ask(t, unaryPath)
		call := func(m string) {
			if _, err := c.CallUnary(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{Reason: m})); err != nil {
				t.Errorf("warm %v: %v", warm, err)
			}
		}
		if warm {
			call("a")
		}
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { call(body) })
		}
		wg.Wait()
	}
}

// A reader that stops for less than the answer's time goes on: 1 s of 10 s here, as 10 s of the 2 minutes by default.
func TestAReaderThatPausesGetsTheWholeStream(t *testing.T) {
	if socket.DefaultAnswerTimeout < time.Minute {
		t.Errorf("the default time of an answer is %v; a reader may well pause 40 s", socket.DefaultAnswerTimeout)
	}
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: 10 * time.Second}, nil)
	s, err := n.ask(t, streamPath).CallServerStream(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{FieldPath: "10"}))
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for s.Receive() {
		got++
		if got == 2 {
			time.Sleep(time.Second)
		}
	}
	if s.Err() != nil || got != 5 {
		t.Fatalf("%d messages: %v", got, s.Err())
	}
}

func TestAConnectionNotAcceptedEndsAtItsSixteenthRefusedCall(t *testing.T) {
	n := limitsTLS(t, socket.TLSConfig{AcceptTimeout: time.Minute}, nil)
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
		for range 15 {
			p.write(t, request(id, unaryPath, "", 0, []byte("{}"), true))
			id += 2
		}
		time.Sleep(1500 * time.Millisecond)
		if p.closed.Load() {
			t.Fatalf("%s: closed after 15 refused calls", c.name)
		}
		p.write(t, request(id, unaryPath, "", 0, []byte("{}"), true))
		if c.accepted {
			time.Sleep(1500 * time.Millisecond)
			if p.closed.Load() {
				t.Errorf("%s: closed for its refused calls", c.name)
			}
			continue
		}
		waitFor(t, c.name+": closed", 5*time.Second, p.closed.Load)
	}
}

func TestAReceiveWindowOutOfRangeIsRefusedAtTheStart(t *testing.T) {
	for _, w := range []int{-1, 1000, 1 << 30} {
		cfg := socket.TLSConfig{
			Listen: "127.0.0.1:0", CertFile: "c", KeyFile: "k", Authenticator: fakeAuth{}, Allow: socket.AllowCaller(admitAll),
			ReceiveWindow: w,
		}
		if _, err := socket.ListenTLS(cfg); err == nil {
			t.Errorf("ListenTLS took a receive window of %d", w)
		}
	}
}
