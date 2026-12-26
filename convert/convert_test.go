package convert_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// echo is a driver whose text is its file, for the tests of the gate and of Send.
type echo struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	gate *convert.Gate
	fail error // what Convert returns, when set
	// Drivers that go wrong: a job that answers nothing and no error, and one that cannot be closed.
	silent    bool
	failClose error

	opened, closed, converted atomic.Int32
}

type echoJob struct {
	bytes.Buffer
	e *echo
}

func (j *echoJob) Convert(context.Context) (*convertv1alpha1.ConvertResponse, error) {
	j.e.converted.Add(1)
	if j.e.fail != nil {
		return nil, j.e.fail
	}
	if j.e.silent {
		return nil, nil //nolint:nilnil // the fault under test
	}
	return &convertv1alpha1.ConvertResponse{Pieces: []*convertv1alpha1.Piece{{Text: j.String()}}}, nil
}

func (j *echoJob) Close() error { j.e.closed.Add(1); return j.e.failClose }

func (e *echo) Convert(ctx context.Context, s *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := e.gate.Do(ctx, s, func(*convertv1alpha1.Source) (convert.Job, error) {
		e.opened.Add(1)
		return &echoJob{e: e}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func serve(t *testing.T, inputBytes uint64) (*echo, convertv1alpha1connect.ConvertServiceClient) {
	t.Helper()
	gate, err := convert.NewGate([]string{"text/x-echo"}, &convertv1alpha1.Limits{InputBytes: inputBytes, TextBytes: 1 << 20, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	e := &echo{gate: gate}
	mux := http.NewServeMux()
	mux.Handle(convertv1alpha1connect.NewConvertServiceHandler(e, codec.HandlerOptions()...))
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return e, convertv1alpha1connect.NewConvertServiceClient(s.Client(), s.URL)
}

func source(size int) *convertv1alpha1.Source {
	return &convertv1alpha1.Source{Size: uint64(size), MediaType: "text/x-echo"} //nolint:gosec // a test size
}

func TestSendSendsTheWholeFileInChunks(t *testing.T) {
	_, c := serve(t, 8<<20)
	for _, size := range []int{1, convert.ChunkBytes, 5*convert.ChunkBytes + 7} {
		file := strings.Repeat("x", size)
		res, err := convert.Send(t.Context(), c, source(size), iotest.HalfReader(strings.NewReader(file)))
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if res.GetPieces()[0].GetText() != file {
			t.Fatalf("%d bytes: the file did not arrive as sent", size)
		}
	}
}

// failAtEnd is a reader that hashes and finds at its end that the file is not the expected one.
type failAtEnd struct {
	r   io.Reader
	err error
}

func (f failAtEnd) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if errors.Is(err, io.EOF) {
		err = f.err
	}
	return n, err
}

func TestSendCancelsOnAReaderThatFailsOrHasAnotherSize(t *testing.T) {
	digest := errors.New("another digest")
	for name, tc := range map[string]struct {
		size int
		r    io.Reader
		want error
	}{
		"short":                        {10, strings.NewReader("123"), convert.ErrSize},
		"long":                         {2, strings.NewReader("123"), convert.ErrSize},
		"fails at once":                {10, iotest.ErrReader(digest), digest},
		"fails at its end":             {3, failAtEnd{strings.NewReader("123"), digest}, digest},
		"fails with the last bytes":    {3, iotest.DataErrReader(failAtEnd{strings.NewReader("123"), digest}), digest},
		"fails after a chunk was sent": {convert.ChunkBytes + 1, io.MultiReader(bytes.NewReader(make([]byte, convert.ChunkBytes)), iotest.ErrReader(digest)), digest},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := serve(t, 8<<20)
			res, err := convert.Send(t.Context(), c, source(tc.size), tc.r)
			var re *convert.ReadError
			if res != nil || !errors.As(err, &re) || !errors.Is(err, tc.want) {
				t.Fatalf("Send = %v, %v; want a ReadError of %v", res, err, tc.want)
			}
			if class, _ := convert.Classify(err); class != convert.Unexplained {
				t.Errorf("a reader's error is classified %d", class)
			}
			// The driver converted nothing of a cancelled file, and its one place is free again.
			for end := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
				_, err = convert.Send(t.Context(), c, source(2), strings.NewReader("ok"))
				if class, _ := convert.Classify(err); class != convert.Later || time.Now().After(end) {
					break
				}
			}
			if err != nil {
				t.Fatalf("the next file: %v", err)
			}
			if got := e.converted.Load(); got != 1 {
				t.Errorf("%d files were converted, want the last alone", got)
			}
			// The server may come to the cancelled call late, also after the next file: its job is closed all the same.
			for end := time.Now().Add(time.Minute); e.opened.Load() != e.closed.Load() && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			if e.opened.Load() != e.closed.Load() {
				t.Errorf("%d jobs opened, %d closed", e.opened.Load(), e.closed.Load())
			}
		})
	}
}

func TestSendSortsARefusalByItsReason(t *testing.T) {
	e, c := serve(t, 4)
	_, err := convert.Send(t.Context(), c, source(5*convert.ChunkBytes), bytes.NewReader(make([]byte, 5*convert.ChunkBytes)))
	if class, reason := convert.Classify(err); class != convert.Never || reason != convert.ReasonBound || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("over the limit: %v (%d %q)", err, class, reason)
	}
	for reason, want := range map[string]convert.Class{
		convert.ReasonEncrypted: convert.Never, convert.ReasonSlow: convert.Retry, convert.ReasonKilled: convert.Retry,
		convert.ReasonEngine: convert.Sick, "nonsense": convert.Retry,
	} {
		e.fail = convert.Refuse(reason)
		_, err = convert.Send(t.Context(), c, source(2), strings.NewReader("ok"))
		if class, _ := convert.Classify(err); class != want {
			t.Errorf("%s: class %d, want %d (%v)", reason, class, want, err)
		}
	}
	// A driver's own error reaches the host as killed, with nothing of its text.
	e.fail = errors.New("the file says hello")
	_, err = convert.Send(t.Context(), c, source(2), strings.NewReader("ok"))
	if _, reason := convert.Classify(err); reason != convert.ReasonKilled || strings.Contains(err.Error(), "hello") {
		t.Errorf("a driver's own error: %v", err)
	}
	for name, set := range map[string]func(){
		"no answer and no error":  func() { e.fail, e.silent = nil, true },
		"a job that cannot close": func() { e.fail, e.silent, e.failClose = nil, false, errors.New("close") },
	} {
		e.silent, e.failClose = false, nil
		set()
		_, err = convert.Send(t.Context(), c, source(2), strings.NewReader("ok"))
		if _, reason := convert.Classify(err); reason != convert.ReasonKilled {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNewGateRefusesLimits(t *testing.T) {
	types := []string{"a/b"}
	for _, l := range []*convertv1alpha1.Limits{
		{Concurrency: 1, TextBytes: 1}, {InputBytes: 1, TextBytes: 1}, {InputBytes: 1, Concurrency: 1},
		{InputBytes: 1, Concurrency: 1, TextBytes: convert.MaxTextBytes + 1},
	} {
		if _, err := convert.NewGate(types, l); err == nil {
			t.Errorf("%v: not refused", l)
		}
	}
	if _, err := convert.NewGate(types, &convertv1alpha1.Limits{InputBytes: 1, Concurrency: 1, TextBytes: convert.MaxTextBytes}); err != nil {
		t.Error(err)
	}
}

func TestCleanAndCut(t *testing.T) {
	for in, want := range map[string]string{
		"a\x00b\r\n\tc\x1b\x7f\u0085d\xff\fе": "ab\n\tcdе",
		// Direction controls and the byte order mark go; line and paragraph separators become a line feed.
		"a\u202ab\u202ec\u2066d\u2069e\ufefff\u2028g\u2029h": "abcdef\ng\nh",
		// The joiners and the direction marks stay: some scripts need them.
		"a\u200bb\u200cc\u200dd\u200ee": "a\u200bb\u200cc\u200dd\u200ee",
	} {
		if got := convert.Clean(in); got != want {
			t.Errorf("Clean(%+q) = %+q, want %+q", in, got, want)
		}
	}
	pieces := func() []*convertv1alpha1.Piece {
		return []*convertv1alpha1.Piece{{Text: "ab"}, {Text: ""}, {Text: "жжж"}, {Text: "cd"}}
	}
	// The three pieces count 130, 134 and 130.
	const all = 394
	for limit, want := range map[uint64]string{1 << 20: "ab|жжж|cd", all: "ab|жжж|cd", all - 1: "ab|жжж|c", 260: "ab|ж", 130: "ab", 129: "a", 128: "", 20: "", 0: ""} {
		kept, cut := convert.Cut(pieces(), limit)
		var texts []string
		for _, p := range kept {
			if !utf8.ValidString(p.GetText()) || p.GetText() == "" {
				t.Errorf("limit %d: a piece %q", limit, p.GetText())
			}
			texts = append(texts, p.GetText())
		}
		if got := strings.Join(texts, "|"); got != want || cut != (limit < all) {
			t.Errorf("limit %d: %q, cut %v", limit, got, cut)
		}
	}
	for text, want := range map[uint64]int{0: 4 << 20, 1 << 20: 4 << 20, 3 << 20: 6<<20 + 64<<10, 16 << 20: 32<<20 + 64<<10} {
		if got := convert.ClientReadLimit(text); got != want {
			t.Errorf("ClientReadLimit(%d) = %d, want %d", text, got, want)
		}
	}
}

// One message of a request is bounded, so that a caller cannot make a driver hold more than its limits say.
func TestAMessageOverTheReadLimit(t *testing.T) {
	gate, err := convert.NewGate([]string{"text/x-echo"}, &convertv1alpha1.Limits{InputBytes: 8 << 20, TextBytes: 1 << 20, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	e := &echo{gate: gate}
	mux := http.NewServeMux()
	mux.Handle(convert.NewHandler(e, convert.Upload{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s := convertv1alpha1connect.NewConvertServiceClient(srv.Client(), srv.URL).Convert(t.Context())
	// An error of Send says only that the stream ended: the reason is what CloseAndReceive returns.
	_ = s.Send(&convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Source{Source: source(convert.ReadMaxBytes + 1)}})
	_ = s.Send(&convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Chunk{Chunk: make([]byte, convert.ReadMaxBytes+1)}})
	_, err = s.CloseAndReceive()
	if connect.CodeOf(err) != connect.CodeResourceExhausted || e.converted.Load() != 0 {
		t.Fatalf("%v, %d conversions", err, e.converted.Load())
	}
}
