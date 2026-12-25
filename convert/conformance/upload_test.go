package conformance_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/refusal"
	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/socket"
)

// The bounds of an upload, on the socket a driver is served on: over HTTP/2 without TLS, as the kit and a host's client speak, and
// over HTTP/1.1.

// slowEngine is a driver with one place whose engine takes a given time, and stops when its call is gone.
type slowEngine struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	gate  *convert.Gate
	takes time.Duration
}

func (d *slowEngine) Convert(ctx context.Context, s *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := d.gate.Do(ctx, s, func(*convertv1alpha1.Source) (convert.Job, error) { return &slowJob{d.takes}, nil })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

type slowJob struct{ takes time.Duration }

func (*slowJob) Write(b []byte) (int, error) { return len(b), nil }
func (*slowJob) Close() error                { return nil }
func (j *slowJob) Convert(ctx context.Context) (*convertv1alpha1.ConvertResponse, error) {
	select {
	case <-time.After(j.takes):
		return &convertv1alpha1.ConvertResponse{Build: "slow"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// serveSocket serves a slow driver on a UNIX socket and returns the socket's path.
func serveSocket(t *testing.T, takes time.Duration, upload convert.Upload) string {
	t.Helper()
	gate, err := convert.NewGate([]string{conformance.PlainMediaType}, &convertv1alpha1.Limits{
		InputBytes: 1 << 20, TextBytes: 1 << 20, Concurrency: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "c") // short: a socket path has a small limit
	if err != nil {
		t.Fatal(err)
	}
	path, h := convert.NewHandler(&slowEngine{gate: gate, takes: takes}, upload)
	sock := filepath.Join(dir, "s")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- socket.Serve(ctx, socket.Config{Socket: sock}, path, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		_ = os.RemoveAll(dir)
	})
	for range 200 {
		if c, err := net.Dial("unix", sock); err == nil {
			_ = c.Close()
			return sock
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no socket")
	return ""
}

const half = 8

func uploadMessages() (source, first, second *convertv1alpha1.ConvertRequest) {
	chunk := func(b []byte) *convertv1alpha1.ConvertRequest {
		return &convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Chunk{Chunk: b}}
	}
	source = &convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Source{
		Source: &convertv1alpha1.Source{Size: 2 * half, MediaType: conformance.PlainMediaType},
	}}
	return source, chunk(make([]byte, half)), chunk(make([]byte, half))
}

func good(ctx context.Context, sock string) error {
	source, first, second := uploadMessages()
	stream := conformance.Dial(sock).Convert(ctx)
	for _, m := range []*convertv1alpha1.ConvertRequest{source, first, second} {
		if stream.Send(m) != nil {
			break
		}
	}
	_, err := stream.CloseAndReceive()
	return err
}

// stall sends the source and half of the file and returns the function that reads what the driver answered. A timeout that is not 0
// is named to the driver.
type stall func(t *testing.T, sock string, timeout time.Duration) (answer func() string)

// stallHTTP2 is a host of the generated client, over h2c.
func stallHTTP2(t *testing.T, sock string, timeout time.Duration) func() string {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	// The timeout is put in the header by hand: with a deadline on its context the client would give up by itself.
	bare, stop := context.WithCancel(context.WithoutCancel(ctx))
	t.Cleanup(stop)
	stream := conformance.Dial(sock).Convert(bare)
	if timeout != 0 {
		stream.RequestHeader().Set("Connect-Timeout-Ms", strconv.FormatInt(timeout.Milliseconds(), 10))
	}
	source, first, _ := uploadMessages()
	for _, m := range []*convertv1alpha1.ConvertRequest{source, first} {
		if stream.Send(m) != nil {
			break // the answer says why
		}
	}
	return func() string {
		_, err := stream.CloseAndReceive()
		if r, ok := refusal.Reason(err); ok {
			return "reason " + r
		}
		return connect.CodeOf(err).String()
	}
}

// stallHTTP1 is a host that speaks HTTP/1.1 itself: chunked, a message in a frame of five bytes and its protobuf.
func stallHTTP1(t *testing.T, sock string, timeout time.Duration) func() string {
	body, write := io.Pipe()
	t.Cleanup(func() { _ = write.Close() })
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	tr := &http.Transport{Protocols: &protocols, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}
	t.Cleanup(tr.CloseIdleConnections)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://convert"+convertv1alpha1connect.ConvertServiceConvertProcedure, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/connect+proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	if timeout != 0 {
		req.Header.Set("Connect-Timeout-Ms", strconv.FormatInt(timeout.Milliseconds(), 10))
	}
	answer := make(chan string, 1)
	go func() {
		res, err := tr.RoundTrip(req)
		if err != nil {
			answer <- "no answer: " + err.Error()
			return
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		answer <- res.Proto + " " + string(b)
	}()
	source, first, _ := uploadMessages()
	for _, m := range []*convertv1alpha1.ConvertRequest{source, first} {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(b))) //nolint:gosec // a few bytes
		if _, err := write.Write(append(frame, b...)); err != nil {
			t.Fatal(err)
		}
	}
	return func() string {
		select {
		case a := <-answer:
			return a
		case <-time.After(time.Minute):
			return "no answer"
		}
	}
}

// isBusy reports the refusal of a driver with no free place.
func isBusy(err error) bool {
	_, reason := convert.Classify(err)
	return reason == convert.ReasonBusy
}

// untilFree sends good files until one finds the place free, and returns its outcome.
func untilFree(ctx context.Context, sock string) error {
	end := time.Now().Add(time.Minute)
	for {
		err := good(ctx, sock)
		if !isBusy(err) || time.Now().After(end) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// bound is the bound of the upload in the test of a stalled one: long enough to see the driver busy before it passes.
const bound = 4 * time.Second

func TestAStalledUploadFreesItsPlace(t *testing.T) {
	for protocol, host := range map[string]stall{"h2c": stallHTTP2, "http1": stallHTTP1} {
		for name, tc := range map[string]struct {
			upload  convert.Upload
			timeout time.Duration
		}{
			"by the call's timeout": {convert.Upload{}, bound},
			"by the idle limit":     {convert.Upload{Idle: bound}, 0},
			"by the cap":            {convert.Upload{Max: bound}, 0},
		} {
			t.Run(protocol+" "+name, func(t *testing.T) {
				t.Parallel()
				sock := serveSocket(t, 0, tc.upload)
				// The stalled upload has the place once the driver says busy. A look that came first took the place itself and
				// left the stalled one without: then again, with more time.
				var answer func() string
				for pause := 50 * time.Millisecond; ; pause *= 2 {
					answer = host(t, sock, tc.timeout)
					time.Sleep(pause)
					if isBusy(good(t.Context(), sock)) {
						break
					}
					if pause > 10*time.Second {
						t.Fatal("the driver is never busy while an upload stalls")
					}
					if err := untilFree(t.Context(), sock); err != nil {
						t.Fatal(err)
					}
				}
				if err := untilFree(t.Context(), sock); err != nil {
					t.Errorf("after the bound: %v", err)
				}
				got := answer()
				if !strings.Contains(got, "deadline_exceeded") || strings.Contains(got, "reason") {
					t.Errorf("the stalled host got %q, want deadline_exceeded and no reason", got)
				}
				if protocol == "http1" && !strings.HasPrefix(got, "HTTP/1.1 ") {
					t.Errorf("not over HTTP/1.1: %q", got)
				}
			})
		}
	}
}

// The bounds are the upload's: once the request is read they cut nothing, on either protocol.
func TestTheBoundsOfTheUploadDoNotCutTheConversion(t *testing.T) {
	// The engine takes longer than both bounds; the bounds are far more than a request of three small messages takes to arrive.
	sock := serveSocket(t, 4*time.Second, convert.Upload{Idle: 2 * time.Second, Max: 3 * time.Second})
	t.Run("h2c", func(t *testing.T) {
		if err := good(t.Context(), sock); err != nil {
			t.Error(err)
		}
	})
	t.Run("http1", func(t *testing.T) {
		source, first, second := uploadMessages()
		var body strings.Builder
		for _, m := range []*convertv1alpha1.ConvertRequest{source, first, second} {
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			body.Write(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(b)))) //nolint:gosec // a few bytes
			body.Write(b)
		}
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		tr := &http.Transport{Protocols: &protocols, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}
		defer tr.CloseIdleConnections()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://convert"+convertv1alpha1connect.ConvertServiceConvertProcedure, strings.NewReader(body.String()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/connect+proto")
		req.Header.Set("Connect-Protocol-Version", "1")
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		got, err := io.ReadAll(res.Body)
		if err != nil || res.ProtoMajor != 1 || !strings.Contains(string(got), "slow") || strings.Contains(string(got), `"error"`) {
			t.Errorf("%s %d %q %v", res.Proto, res.StatusCode, got, err)
		}
	})
}
