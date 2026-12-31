package socket_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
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

// The limits of the connections: streams, frames, and the time an answer may take to be taken.

const (
	unaryPath  = "/atoom.test.v1.Limits/Unary"
	streamPath = "/atoom.test.v1.Limits/Stream"

	typeData, typeHeaders, typeReset, typeSettings, typeGoAway, typeWindow, typeContinuation = 0, 1, 3, 4, 7, 8, 9
	flagEndStream, flagAck, flagEndHeaders                                                   = 1, 1, 4

	largestFrame = 16 << 10
)

// limitsHandler answers unaryPath with a message of as many bytes as FieldPath says (the message it was sent when it says nothing),
// and streamPath with five messages with a pause of as many milliseconds as FieldPath says.
func limitsHandler(done chan<- error) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(unaryPath, connect.NewUnaryHandler(unaryPath,
		func(_ context.Context, r *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
			out := &commonv1alpha1.Refusal{Reason: r.Msg.Reason}
			if n, err := strconv.Atoi(r.Msg.FieldPath); err == nil {
				out.Reason = strings.Repeat("a", n)
			}
			return connect.NewResponse(out), nil
		}))
	mux.Handle(streamPath, connect.NewServerStreamHandler(streamPath,
		func(_ context.Context, r *connect.Request[commonv1alpha1.Refusal], s *connect.ServerStream[commonv1alpha1.Refusal]) error {
			pause, _ := strconv.Atoi(r.Msg.FieldPath)
			for i := range 5 {
				time.Sleep(time.Duration(pause) * time.Millisecond)
				if err := s.Send(&commonv1alpha1.Refusal{Reason: strconv.Itoa(i)}); err != nil {
					return err
				}
			}
			return nil
		}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/raw" {
			mux.ServeHTTP(w, r)
			return
		}
		// Writes until the writer says no, and reports that.
		chunk := make([]byte, 1<<20)
		var err error
		for range 64 {
			if _, err = w.Write(chunk); err != nil {
				break
			}
		}
		if done != nil {
			done <- err
		}
	})
}

// limitsTLS serves limitsHandler on the network listener.
func limitsTLS(t *testing.T, cfg socket.TLSConfig, done chan<- error) network {
	t.Helper()
	ca := sockettest.NewCA(t, "atoom test CA")
	cfg.CertFile, cfg.KeyFile = ca.ServerFiles(t, "127.0.0.1", "localhost")
	cfg.Authenticator, cfg.Allow = fakeAuth{}, socket.AllowCaller(admitAll)
	if cfg.Listener == nil {
		cfg.Listen = "127.0.0.1:0"
	}
	b, err := socket.ListenTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serveBound(t, b, limitsHandler(done))
	return network{addr: b.Addr().String(), ca: ca}
}

// limitsUnix serves limitsHandler on a UNIX socket and returns its path.
func limitsUnix(t *testing.T, cfg socket.Config) string {
	t.Helper()
	cfg.Socket = filepath.Join(shortDir(t), "s")
	b, err := socket.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serveBound(t, b, limitsHandler(nil))
	return cfg.Socket
}

func serveBound(t *testing.T, b *socket.Bound, h http.Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, "/", h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
}

// peer is a client of HTTP/2 written by hand, so that it decides what it takes.
type peer struct {
	c       net.Conn
	mu      sync.Mutex
	streams atomic.Int32 // how many the server allows
	resets  atomic.Int32
	heads   atomic.Int32
	ended   atomic.Int32 // streams whose answer arrived whole
	data    atomic.Int64
	ready   chan struct{}
	closed  atomic.Bool // the server's end of the connection
}

func h2Frame(kind, flags byte, stream uint32, p []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(p))) //nolint:gosec // the test's frames are small
	b = append(b[1:], kind, flags)
	b = binary.BigEndian.AppendUint32(b, stream)
	return append(b, p...)
}

// newPeer speaks on c, with window as the first window of each stream, and reads what the server sends.
func newPeer(t *testing.T, c net.Conn, window uint32) *peer {
	t.Helper()
	p := &peer{c: c, ready: make(chan struct{})}
	t.Cleanup(func() { _ = c.Close() })
	setting := binary.BigEndian.AppendUint32([]byte{0, 4}, window)
	p.write(t, append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), h2Frame(typeSettings, 0, 0, setting)...))
	go func() {
		defer p.closed.Store(true)
		head := make([]byte, 9)
		first := true
		for {
			if _, err := io.ReadFull(c, head); err != nil {
				return
			}
			b := make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
			if _, err := io.ReadFull(c, b); err != nil {
				return
			}
			switch kind, flags := head[3], head[4]; {
			case kind == typeSettings && flags&flagAck == 0:
				for i := 0; i+6 <= len(b); i += 6 {
					if binary.BigEndian.Uint16(b[i:]) == 3 {
						p.streams.Store(int32(binary.BigEndian.Uint32(b[i+2:]))) //nolint:gosec // a setting of the test
					}
				}
				p.send(h2Frame(typeSettings, flagAck, 0, nil))
				if first {
					first = false
					close(p.ready)
				}
			case kind == 1: // HEADERS
				p.heads.Add(1)
			case kind == typeReset:
				p.resets.Add(1)
			case kind == typeData:
				p.data.Add(int64(len(b)))
				if flags&flagEndStream != 0 {
					p.ended.Add(1)
				}
			}
		}
	}()
	select {
	case <-p.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("no settings from the server")
	}
	return p
}

func (p *peer) send(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, _ = p.c.Write(b)
}

func (p *peer) write(t *testing.T, b []byte) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := p.c.Write(b); err != nil {
		t.Fatal(err)
	}
}

// literal is a header field, not indexed and not compressed.
func literal(out []byte, name, value string) []byte {
	out = append(out, 0)
	for _, s := range []string{name, value} {
		if n := len(s); n < 127 {
			out = append(out, byte(n))
		} else {
			out = append(out, 127)
			for n -= 127; n >= 128; n >>= 7 {
				out = append(out, byte(n)|0x80)
			}
			out = append(out, byte(n))
		}
		out = append(out, s...)
	}
	return out
}

// request is the frames of one request: its head, with a header of pad bytes, and its body. Without end, the body is not ended.
func request(id uint32, path, token string, pad int, body []byte, end bool) []byte {
	head := []byte{0x83, 0x87} // :method POST, :scheme https
	head = literal(head, ":path", path)
	head = literal(head, ":authority", "localhost")
	head = literal(head, "content-type", "application/json")
	if token != "" {
		head = literal(head, "authorization", "Bearer "+token)
	}
	if pad > 0 {
		head = literal(head, "x-pad", strings.Repeat("x", pad))
	}
	var out []byte
	kind, flags := byte(typeHeaders), byte(0)
	if end && len(body) == 0 {
		flags = flagEndStream
	}
	for {
		n := min(len(head), largestFrame)
		if n == len(head) {
			flags |= flagEndHeaders
		}
		out = append(out, h2Frame(kind, flags, id, head[:n])...)
		if head = head[n:]; len(head) == 0 {
			break
		}
		kind, flags = typeContinuation, 0
	}
	for len(body) > 0 {
		n := min(len(body), largestFrame)
		flags = 0
		if n == len(body) && end {
			flags = flagEndStream
		}
		out = append(out, h2Frame(typeData, flags, id, body[:n])...)
		body = body[n:]
	}
	return out
}

func (n network) peer(t *testing.T, window uint32) *peer {
	t.Helper()
	c, err := tls.Dial("tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	return newPeer(t, c, window)
}

func unixPeer(t *testing.T, path string, window uint32) *peer {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	return newPeer(t, c, window)
}

// waitFor polls what until it is true.
func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", d, what)
		}
	}
}

// residentMiB is the resident memory of the test program.
func residentMiB(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "VmRSS:" {
			kb, _ := strconv.Atoi(f[1])
			return kb >> 10
		}
	}
	t.Fatal("no VmRSS")
	return 0
}

func TestRefusedStreamsAreBounded(t *testing.T) {
	for _, conns := range []int{64, 128} {
		for _, shape := range []struct {
			name      string
			pad, body int
		}{{"long headers", 30 << 10, 0}, {"the largest frame", 0, largestFrame}} {
			t.Run(strconv.Itoa(conns)+" connections, "+shape.name, func(t *testing.T) {
				t.Cleanup(socket.SetRefusalTimeout(3 * time.Second)) // put back once the server has stopped
				n := limitsTLS(t, socket.TLSConfig{}, nil)
				debug.FreeOSMemory()
				start, peak := residentMiB(t), 0
				peers := make([]*peer, conns)
				sent := 0
				var frames []byte
				// Each client writes on its own: a server that reads no further blocks a write until it closes the connection.
				var writes sync.WaitGroup
				for i := range peers {
					peers[i] = n.peer(t, 0)
					streams := int(peers[i].streams.Load())
					if frames == nil {
						for s := range streams {
							frames = append(frames, request(uint32(2*s+1), unaryPath, "", shape.pad, make([]byte, shape.body), shape.body == 0)...)
						}
					}
					p := peers[i]
					writes.Go(func() { p.send(frames) }) // the server may close before it has taken all
					sent += streams
					peak = max(peak, residentMiB(t)-start)
				}
				written := make(chan struct{})
				go func() {
					writes.Wait()
					close(written)
				}()
				for waiting := true; waiting; {
					select {
					case <-written:
						waiting = false
					case <-time.After(50 * time.Millisecond):
					}
					peak = max(peak, residentMiB(t)-start)
				}
				for range 10 {
					time.Sleep(50 * time.Millisecond)
					peak = max(peak, residentMiB(t)-start)
				}
				t.Logf("%d streams, at most %d MiB above the start", sent, peak)
				// The bound leaves room for when the collector runs.
				if peak >= 250 && !raceDetector {
					t.Errorf("%d MiB above the start; want below 250", peak)
				}
				waitFor(t, "every connection ended", 15*time.Second, func() bool {
					for _, p := range peers {
						if !p.closed.Load() {
							return false
						}
					}
					return true
				})
			})
		}
	}
}

// takeSlowly takes the answer of the stream very slowly until the server ends the stream, and says how long that took.
func (p *peer) takeSlowly(t *testing.T, id uint32, limit time.Duration) time.Duration {
	t.Helper()
	begin := time.Now()
	for p.resets.Load() == 0 {
		if p.ended.Load() != 0 {
			t.Fatal("the answer arrived whole: the client was not slow enough")
		}
		if time.Since(begin) > limit {
			t.Fatalf("the stream is still open after %v, %d bytes taken", limit, p.data.Load())
		}
		p.send(h2Frame(typeWindow, 0, id, []byte{0, 0, 0, 1}))
		time.Sleep(200 * time.Millisecond)
	}
	return time.Since(begin)
}

func TestARefusedCallHasAFixedTime(t *testing.T) {
	t.Cleanup(socket.SetRefusalTimeout(time.Second))
	long := socket.Config{Allow: socket.AllowUIDs(), AnswerTimeout: time.Minute}
	for name, p := range map[string]*peer{
		"the network listener": limitsTLS(t, socket.TLSConfig{AnswerTimeout: time.Minute}, nil).peer(t, 0),
		"a UNIX socket":        unixPeer(t, limitsUnix(t, long), 0),
	} {
		p.write(t, request(1, unaryPath, "", 0, []byte("{}"), true))
		t.Logf("%s: ended after %v, %d bytes taken", name, p.takeSlowly(t, 1, 8*time.Second), p.data.Load())
	}
}

func TestACallOverTheReadLimitHasAFixedTime(t *testing.T) {
	t.Cleanup(socket.SetRefusalTimeout(time.Second))
	p := limitsTLS(t, socket.TLSConfig{ReadMaxBytes: 1 << 10, AnswerTimeout: time.Minute}, nil).peer(t, 0)
	p.write(t, request(1, unaryPath, "ns/name", 0, make([]byte, 4<<10), true))
	p.takeSlowly(t, 1, 8*time.Second)
}

func TestARefusedCallWithAnIncompleteBodyEnds(t *testing.T) {
	t.Cleanup(socket.SetRefusalTimeout(time.Second))
	n := limitsTLS(t, socket.TLSConfig{}, nil)
	for _, ct := range []string{"application/json", "application/connect+json"} {
		c, err := tls.Dial("tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "POST "+unaryPath+" HTTP/1.1\r\nHost: localhost\r\nContent-Type: "+ct+"\r\nContent-Length: 1000\r\n\r\n")
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		answer, err := io.ReadAll(c)
		if err != nil || !bytes.HasPrefix(answer, []byte("HTTP/1.1 ")) {
			t.Fatalf("%s: no answer and a closed connection: %q, %v", ct, answer, err)
		}
	}
	p := n.peer(t, 1<<16)
	p.write(t, request(1, unaryPath, "", 0, nil, false))
	waitFor(t, "the stream ended", 10*time.Second, func() bool { return p.resets.Load()+p.ended.Load() > 0 })
}

func TestAnAnswerThatMakesNoProgressIsEnded(t *testing.T) {
	const limit = time.Second
	ask := []byte(`{"fieldPath":"100000"}`)
	for name, p := range map[string]*peer{
		"the network listener": limitsTLS(t, socket.TLSConfig{AnswerTimeout: limit}, nil).peer(t, 0),
		"a UNIX socket":        unixPeer(t, limitsUnix(t, socket.Config{AnswerTimeout: limit}), 0),
	} {
		p.write(t, request(1, unaryPath, "ns/name", 0, ask, true))
		waitFor(t, name+": nothing taken", 10*time.Second, func() bool { return p.resets.Load() == 1 })
		p.resets.Store(0)
		p.write(t, request(3, unaryPath, "ns/name", 0, ask, true))
		p.takeSlowly(t, 3, 10*time.Second)
	}
}

func TestAnHTTP1AnswerThatIsNotReadIsEnded(t *testing.T) {
	done := make(chan error, 1)
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: time.Second}, done)
	c, err := tls.Dial("tcp", n.addr, &tls.Config{RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "POST /raw HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer ns/name\r\nContent-Length: 0\r\n\r\n")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the whole answer was written to a client that reads nothing")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the handler is still writing")
	}
}

// client is a Connect client of a server of this file, over one kind of connection, that counts its connections.
func client(path string, hc *http.Client) *connect.Client[commonv1alpha1.Refusal, commonv1alpha1.Refusal] {
	return connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](hc, "http://limits"+path, connect.WithReadMaxBytes(8<<20))
}

func unixClient(sock string, h2 bool, dials *atomic.Int32) *http.Client {
	var p http.Protocols
	p.SetHTTP1(!h2)
	p.SetUnencryptedHTTP2(h2)
	return &http.Client{Transport: &http.Transport{Protocols: &p, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
}

func TestLargeHonestMessagesAndSlowStreamsArrive(t *testing.T) {
	// The test depends on time: each piece of 4 MiB has this to be taken.
	const limit = 2 * time.Second
	// The streams below are also longer than the server's own time for what it answers itself.
	t.Cleanup(socket.SetRefusalTimeout(limit))
	big := strings.Repeat("a", 4<<20-64)
	n := limitsTLS(t, socket.TLSConfig{AnswerTimeout: limit}, nil)
	sock := limitsUnix(t, socket.Config{AnswerTimeout: limit})
	tlsHTTP1 := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: poolOf(t, n.ca), MinVersion: tls.VersionTLS13}}}
	var dials atomic.Int32
	var wg sync.WaitGroup
	defer wg.Wait()
	for name, c := range map[string]struct {
		hc   *http.Client
		base string
	}{
		"TLS HTTP/2":    {n.dial(t, "ns/name"), "https://" + n.addr},
		"TLS HTTP/1.1":  {tlsHTTP1, "https://" + n.addr},
		"UNIX HTTP/2":   {unixClient(sock, true, &dials), "http://limits"},
		"UNIX HTTP/1.1": {unixClient(sock, false, &dials), "http://limits"},
	} {
		// At once, as each waits for its slow stream.
		wg.Go(func() {
			ask := func(m *commonv1alpha1.Refusal) *connect.Request[commonv1alpha1.Refusal] {
				r := connect.NewRequest(m)
				if name == "TLS HTTP/1.1" {
					r.Header().Set("Authorization", "Bearer ns/name")
				}
				return r
			}
			of := func(path string) *connect.Client[commonv1alpha1.Refusal, commonv1alpha1.Refusal] {
				return connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](c.hc, c.base+path, connect.WithReadMaxBytes(8<<20))
			}
			begin := time.Now()
			res, err := of(unaryPath).CallUnary(context.Background(), ask(&commonv1alpha1.Refusal{Reason: big}))
			if err != nil || res.Msg.Reason != big {
				t.Errorf("%s: 4 MiB each way: %v", name, err)
				return
			}
			t.Logf("%s: 4 MiB each way in %v", name, time.Since(begin))
			s, err := of(streamPath).CallServerStream(context.Background(), ask(&commonv1alpha1.Refusal{FieldPath: "2500"}))
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			got := 0
			for s.Receive() {
				got++
			}
			if s.Err() != nil || got != 5 {
				t.Errorf("%s: %d messages of a slow stream: %v", name, got, s.Err())
			}
		})
	}
}

func TestHTTP1KeepAliveOutlivesTheAnswerTimeout(t *testing.T) {
	var dials atomic.Int32
	c := client(unaryPath, unixClient(limitsUnix(t, socket.Config{AnswerTimeout: 200 * time.Millisecond}), false, &dials))
	for range 4 {
		if _, err := c.CallUnary(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{Reason: "a"})); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
	}
	if n := dials.Load(); n != 1 {
		t.Fatalf("%d connections; want 1", n)
	}
}

func TestOneConnectionOfAUNIXSocketCarries200CallsAtOnce(t *testing.T) {
	sock := filepath.Join(shortDir(t), "s")
	var arrived atomic.Int32
	all := make(chan struct{})
	b, err := socket.Listen(socket.Config{Socket: sock})
	if err != nil {
		t.Fatal(err)
	}
	serveBound(t, b, connect.NewUnaryHandler(unaryPath,
		func(ctx context.Context, _ *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
			if arrived.Add(1) == 201 {
				close(all)
			}
			if arrived.Load() > 1 {
				select {
				case <-all:
				case <-ctx.Done():
				}
			}
			return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
		}))
	var dials atomic.Int32
	c := client(unaryPath, unixClient(sock, true, &dials))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	call := func() {
		if _, err := c.CallUnary(ctx, connect.NewRequest(&commonv1alpha1.Refusal{})); err != nil {
			t.Error(err)
		}
	}
	call() // the connection and its settings
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(call)
	}
	wg.Wait()
	if n := dials.Load(); n != 1 {
		t.Fatalf("%d connections; want 1", n)
	}
}

func TestALimitOfTheConnectionsOutOfRangeIsRefusedAtTheStart(t *testing.T) {
	ca := sockettest.NewCA(t, "atoom test CA")
	cert, key := ca.ServerFiles(t, "localhost")
	for _, c := range []struct {
		streams, frame int
		answer         time.Duration
	}{{-1, 0, 0}, {10001, 0, 0}, {0, 1024, 0}, {0, 1 << 24, 0}, {0, 0, -time.Second}} {
		cfg := socket.TLSConfig{
			Listen: "127.0.0.1:0", CertFile: cert, KeyFile: key, Authenticator: fakeAuth{}, Allow: socket.AllowCaller(admitAll),
			MaxConcurrentStreams: c.streams, MaxReadFrameSize: c.frame, AnswerTimeout: c.answer,
		}
		if b, err := socket.ListenTLS(cfg); err == nil {
			_ = b.Close()
			t.Errorf("ListenTLS took %+v", c)
		}
		u := socket.Config{
			Socket: filepath.Join(shortDir(t), "s"), MaxConcurrentStreams: c.streams, MaxReadFrameSize: c.frame, AnswerTimeout: c.answer,
		}
		if b, err := socket.Listen(u); err == nil {
			_ = b.Close()
			t.Errorf("Listen took %+v", c)
		}
	}
	n := limitsTLS(t, socket.TLSConfig{MaxConcurrentStreams: 3}, nil)
	sock := limitsUnix(t, socket.Config{})
	if got, unix, def := n.peer(t, 0).streams.Load(), unixPeer(t, sock, 0).streams.Load(), limitsTLS(t, socket.TLSConfig{}, nil).peer(t, 0).streams.Load(); got != 3 || unix != 250 || def != 100 {
		t.Errorf("streams allowed: %d, %d on a UNIX socket, %d by default", got, unix, def)
	}
}
