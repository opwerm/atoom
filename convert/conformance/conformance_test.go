package conformance_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/convert"
	"atoom.id/convert/conformance"
	"atoom.id/convert/conformance/plain"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

func options() conformance.Options {
	return conformance.Options{BusyWait: 2 * time.Second, CallTimeout: 30 * time.Second}
}

// The test driver holds to every case, with the default limits and with limits under which the large answer runs.
func TestThePlainDriverPasses(t *testing.T) {
	large := plain.DefaultLimits()
	large.TextBytes, large.Pages, large.Concurrency = 6<<20, 100, 1
	for name, tc := range map[string]struct {
		limits  *convertv1alpha1.Limits
		skipped []string
	}{
		"default": {plain.DefaultLimits(), []string{"a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed"}},
		"large":   {large, []string{"a_file_is_not_sent_further_than_allowed"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := plain.New(tc.limits)
			if err != nil {
				t.Fatal(err)
			}
			path, h := d.Handler()
			c, stop := conformance.InProcess(path, h)
			defer stop()
			var names, skipped []string
			for _, r := range conformance.Run(t.Context(), c, options()) {
				names = append(names, r.Name)
				if r.Skipped != "" {
					skipped = append(skipped, r.Name)
				}
				if r.Err != nil {
					t.Errorf("%s: %v", r.Name, r.Err)
				}
			}
			if !slices.Equal(names, conformance.Cases()) {
				t.Errorf("cases run: %q", names)
			}
			if !slices.Equal(skipped, tc.skipped) {
				t.Errorf("cases skipped: %q, want %q", skipped, tc.skipped)
			}
		})
	}
}

// A driver that leaves its machine passes when it holds the reach, and is caught when it does not.
func TestTheKitHoldsTheReach(t *testing.T) {
	for name, tc := range map[string]struct {
		ignores bool
		want    []string
	}{
		"holds":   {false, nil},
		"ignores": {true, []string{"a_file_is_not_sent_further_than_allowed"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := plain.NewClaiming(plain.DefaultLimits(), convertv1alpha1.Reach_REACH_NETWORK)
			if err != nil {
				t.Fatal(err)
			}
			var f faults
			if tc.ignores {
				f.stream = func(s convert.Stream) convert.Stream { return widened{s} }
			}
			path, h := convert.NewHandler(wrong{d, f}, convert.Upload{})
			c, stop := conformance.InProcess(path, h)
			defer stop()
			var failed []string
			for _, r := range conformance.Run(t.Context(), c, options()) {
				if r.Err != nil {
					t.Logf("%s: %v", r.Name, r.Err)
					failed = append(failed, r.Name)
				}
			}
			if !slices.Equal(failed, tc.want) {
				t.Errorf("failed cases %q, want %q", failed, tc.want)
			}
		})
	}
}

// widened allows every source the widest reach, as a driver that does not look would.
type widened struct{ convert.Stream }

func (w widened) Msg() *convertv1alpha1.ConvertRequest {
	m := w.Stream.Msg()
	if src := m.GetSource(); src != nil {
		src.AllowedReach = convertv1alpha1.Reach_REACH_HOSTED
	}
	return m
}

// The kit judges the test driver rightly at the edges of the limits, too.
func TestThePlainDriverPassesUnderOtherLimits(t *testing.T) {
	for name, change := range map[string]func(*convertv1alpha1.Limits){
		"a small input":  func(l *convertv1alpha1.Limits) { l.InputBytes = 4 << 10 },
		"one page":       func(l *convertv1alpha1.Limits) { l.Pages = 1 },
		"no page limit":  func(l *convertv1alpha1.Limits) { l.Pages = 0 },
		"one place":      func(l *convertv1alpha1.Limits) { l.Concurrency = 1 },
		"many places":    func(l *convertv1alpha1.Limits) { l.Concurrency = 100 },
		"most text":      func(l *convertv1alpha1.Limits) { l.TextBytes = convert.MaxTextBytes },
		"the least text": func(l *convertv1alpha1.Limits) { l.TextBytes = conformance.MinTextBytes },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			limits := plain.DefaultLimits()
			change(limits)
			if got := failures(t, limits, faults{}); len(got) != 0 {
				t.Errorf("failed cases %q", got)
			}
		})
	}
}

// Under the smallest text_bytes the kit needs, it says so and judges nothing.
func TestTheKitSaysWhichTextBytesItNeeds(t *testing.T) {
	limits := plain.DefaultLimits()
	limits.TextBytes = 20
	d, err := plain.New(limits)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	defer stop()
	res := conformance.Run(t.Context(), c, options())
	if len(res) != 1 || res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "needs a text_bytes of at least 1024") {
		t.Errorf("results: %+v", res)
	}
}

// faults are what a deliberately wrong driver does, each between the test driver and its caller.
type faults struct {
	stream func(convert.Stream) convert.Stream
	// answer changes an outcome.
	answer func(*convertv1alpha1.ConvertResponse, error) (*convertv1alpha1.ConvertResponse, error)
	// drained runs when all of the request was read, while the call holds its place; its error replaces the answer.
	drained func(context.Context) error
	// before runs before a call; its error is the answer.
	before func() error
	// reports changes the limits Capabilities names, and not those the driver keeps.
	reports func(*convertv1alpha1.Limits)
	// unbounded serves the driver with no bounds of the upload.
	unbounded bool
}

type wrong struct {
	*plain.Driver
	f faults
}

func (w wrong) Capabilities(ctx context.Context, req *connect.Request[convertv1alpha1.CapabilitiesRequest]) (*connect.Response[convertv1alpha1.CapabilitiesResponse], error) {
	res, err := w.Driver.Capabilities(ctx, req)
	if err == nil && w.f.reports != nil {
		w.f.reports(res.Msg.Limits)
	}
	return res, err
}

func (w wrong) Convert(ctx context.Context, s *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	if w.f.before != nil {
		if err := w.f.before(); err != nil {
			return nil, err
		}
	}
	var stream convert.Stream = s
	if w.f.stream != nil {
		stream = w.f.stream(stream)
	}
	end := &ending{Stream: stream}
	if w.f.drained != nil {
		end.whole = func() { end.err = w.f.drained(ctx) }
	}
	res, err := w.Serve(ctx, end)
	if end.err != nil {
		return nil, end.err
	}
	if w.f.answer != nil {
		res, err = w.f.answer(res, err)
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// ending runs whole when a request came whole: its stream ended with no error. The gate holds the call's place then, so what a
// wrong driver does there is done before the place is free.
type ending struct {
	convert.Stream
	whole func()
	err   error
}

func (e *ending) Receive() bool {
	ok := e.Stream.Receive()
	if !ok && e.Err() == nil && e.whole != nil {
		e.whole()
	}
	return ok
}

// failures runs the kit against a wrong driver and returns the names of the cases that failed.
func failures(t *testing.T, limits *convertv1alpha1.Limits, f faults) (names []string) {
	t.Helper()
	d, err := plain.New(limits)
	if err != nil {
		t.Fatal(err)
	}
	path, h := convert.NewHandler(wrong{d, f}, convert.Upload{})
	if f.unbounded {
		path, h = convertv1alpha1connect.NewConvertServiceHandler(wrong{d, f}, codec.HandlerOptions()...)
	}
	c, stop := conformance.InProcess(path, h)
	defer stop()
	for _, r := range conformance.Run(t.Context(), c, options()) {
		if r.Err != nil {
			t.Logf("%s: %v", r.Name, r.Err)
			names = append(names, r.Name)
		}
	}
	return names
}

// short is a request that is watched for ending before its size.
type short struct {
	convert.Stream
	size, got uint64
	found     func()
}

func (s *short) Receive() bool {
	if s.Stream.Receive() {
		if src := s.Msg().GetSource(); src != nil {
			s.size = src.GetSize()
		}
		s.got += uint64(len(s.Msg().GetChunk()))
		return true
	}
	if s.Err() == nil && s.got > 0 && s.got < s.size {
		s.found()
	}
	return false
}

// forgiving takes a file that is shorter than it was said to be, and answers it.
func forgiving() faults {
	var cut atomic.Bool
	return faults{
		stream: func(s convert.Stream) convert.Stream { return &short{Stream: s, found: func() { cut.Store(true) }} },
		answer: func(res *convertv1alpha1.ConvertResponse, err error) (*convertv1alpha1.ConvertResponse, error) {
			if r, _ := refusal.Reason(err); r == convert.ReasonSchema && cut.Swap(false) {
				return &convertv1alpha1.ConvertResponse{}, nil
			}
			return res, err
		},
	}
}

// kept is what a wrong driver keeps of the last request. It is locked: the kit calls at once.
type kept struct {
	mu sync.Mutex
	b  strings.Builder
}

func (k *kept) reset() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.b.Reset()
}

func (k *kept) add(b []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.b.Write(b)
}

func (k *kept) text() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.ToValidUTF8(k.b.String(), "?")
}

// spy keeps the bytes of a request, and tells when it ended badly.
type spy struct {
	convert.Stream
	seen   *kept
	broken func(error)
}

func (s spy) Receive() bool {
	ok := s.Stream.Receive()
	if ok && s.seen != nil {
		s.seen.add(s.Msg().GetChunk())
	}
	if !ok && s.Err() != nil && s.broken != nil {
		s.broken(s.Err())
	}
	return ok
}

// quoting puts the content of a file that was refused into the message of the refusal.
func quoting() faults {
	var seen kept
	return faults{
		stream: func(s convert.Stream) convert.Stream {
			seen.reset()
			return spy{Stream: s, seen: &seen}
		},
		answer: func(res *convertv1alpha1.ConvertResponse, err error) (*convertv1alpha1.ConvertResponse, error) {
			// The reason and the code are right: only the field path says what the file holds.
			if reason, _ := refusal.Reason(err); reason == convert.ReasonBroken || reason == convert.ReasonKind {
				return nil, refusal.New(connect.CodeFailedPrecondition, reason, seen.text())
			}
			return res, err
		},
	}
}

// stuckAfterCancel gives the engine error to the one call that follows a call that was cancelled while its bytes came.
func stuckAfterCancel() faults {
	var broken atomic.Bool
	return faults{
		stream: func(s convert.Stream) convert.Stream {
			return spy{Stream: s, broken: func(err error) {
				// A host that froze is another case's: this driver breaks after a cancellation alone.
				if connect.CodeOf(err) != connect.CodeDeadlineExceeded {
					broken.Store(true)
				}
			}}
		},
		before: func() error {
			if broken.Swap(false) {
				return convert.Refuse(convert.ReasonEngine)
			}
			return nil
		},
	}
}

// stuckInEngine does the same after a call that was cancelled while the engine ran: the next call that is not itself given up gets
// the engine error.
func stuckInEngine() faults {
	var broken atomic.Bool
	return faults{drained: func(ctx context.Context) error {
		// The engine takes a while, so that a cancellation finds it at work.
		select {
		case <-ctx.Done():
			broken.Store(true)
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
		if broken.Swap(false) {
			return convert.Refuse(convert.ReasonEngine)
		}
		return nil
	}}
}

func response(change func(*convertv1alpha1.ConvertResponse)) faults {
	return faults{answer: func(res *convertv1alpha1.ConvertResponse, err error) (*convertv1alpha1.ConvertResponse, error) {
		if err == nil {
			change(res)
		}
		return res, err
	}}
}

func reason(from, to string) faults {
	return faults{answer: func(res *convertv1alpha1.ConvertResponse, err error) (*convertv1alpha1.ConvertResponse, error) {
		if r, _ := refusal.Reason(err); r == from {
			err = convert.Refuse(to)
		}
		return res, err
	}}
}

// retyped is a request whose source was changed on the way.
type retyped struct {
	convert.Stream
	change func(*convertv1alpha1.Source)
}

func (s retyped) Receive() bool {
	ok := s.Stream.Receive()
	if src := s.Msg().GetSource(); ok && src != nil {
		s.change(src)
	}
	return ok
}

// guessing takes a source with no media type.
func guessing() faults {
	return faults{stream: func(s convert.Stream) convert.Stream {
		return retyped{s, func(src *convertv1alpha1.Source) {
			if src.MediaType == "" {
				src.MediaType = conformance.PlainMediaType
			}
		}}
	}}
}

// emptyIsBroken calls an empty file broken.
func emptyIsBroken() faults {
	var empty atomic.Bool
	return faults{
		stream: func(s convert.Stream) convert.Stream {
			return retyped{s, func(src *convertv1alpha1.Source) { empty.Store(src.GetSize() == 0) }}
		},
		answer: func(res *convertv1alpha1.ConvertResponse, err error) (*convertv1alpha1.ConvertResponse, error) {
			if r, _ := refusal.Reason(err); r == convert.ReasonKind && empty.Load() {
				err = convert.Refuse(convert.ReasonBroken)
			}
			return res, err
		},
	}
}

// Every wrong driver fails in the case that is meant for its fault, and in no other.
func TestAWrongDriverFailsInItsCase(t *testing.T) {
	large := plain.DefaultLimits()
	large.TextBytes, large.Pages = 6<<20, 100
	crowded := plain.DefaultLimits()
	crowded.Concurrency = 1000
	// The cases that must see the driver busy cannot go on with a driver that never says so.
	needBusy := []string{
		"a_call_cancelled_while_bytes_are_sent", "a_call_cancelled_while_the_engine_runs",
		"a_stalled_upload_frees_its_place", "many_calls_at_once_answer_or_say_busy",
	}
	for name, tc := range map[string]struct {
		limits *convertv1alpha1.Limits
		faults faults
		fails  string
	}{
		"is never busy":                    {crowded, faults{reports: func(l *convertv1alpha1.Limits) { l.Concurrency = 2 }}, "many_calls_at_once_answer_or_say_busy"},
		"takes a source with no type":      {nil, guessing(), "request_with_no_media_type"},
		"calls an empty file broken":       {nil, emptyIsBroken(), "never_empty_input"},
		"waits for a frozen host for ever": {nil, faults{unbounded: true}, "a_stalled_upload_frees_its_place"},
		"accepts fewer bytes than size":    {nil, forgiving(), "request_with_fewer_bytes_than_size"},
		"quotes the file in a refusal":     {nil, quoting(), "no_refusal_holds_a_word_of_the_file"},
		"reports another build": {nil, response(func(r *convertv1alpha1.ConvertResponse) { r.Build += "-other" }),
			"answers_name_the_engine_and_the_build"},
		"breaks after a cancelled upload": {nil, stuckAfterCancel(), "a_call_cancelled_while_bytes_are_sent"},
		"breaks after a cancelled engine": {nil, stuckInEngine(), "a_call_cancelled_while_the_engine_runs"},
		"never says input_cut": {nil, response(func(r *convertv1alpha1.ConvertResponse) { r.Extent.InputCut = false }),
			"one_page_more_than_the_limit_is_input_cut"},
		"never says text_cut": {nil, response(func(r *convertv1alpha1.ConvertResponse) { r.Extent.TextCut = false }),
			"text_over_the_limit_is_cut"},
		"leaves control characters": {nil, response(func(r *convertv1alpha1.ConvertResponse) {
			for _, p := range r.Pieces {
				if strings.Contains(p.Text, "[31m") {
					p.Text += "\x1b"
				}
			}
		}), "text_holds_no_control_characters"},
		"calls an encrypted file broken": {nil, reason(convert.ReasonEncrypted, convert.ReasonBroken), "never_an_encrypted_file"},
		"calls a full driver sick":       {nil, reason(convert.ReasonBusy, convert.ReasonEngine), "many_calls_at_once_answer_or_say_busy"},
		"drops a large answer's end": {large, response(func(r *convertv1alpha1.ConvertResponse) {
			if r.Extent.TextCut {
				return
			}
			var n int
			for i, p := range r.Pieces {
				if n += len(p.Text); n > 4<<20 {
					r.Pieces = r.Pieces[:i]
					return
				}
			}
		}), "a_large_answer_arrives_whole"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			limits := tc.limits
			if limits == nil {
				limits = plain.DefaultLimits()
			}
			got := failures(t, limits, tc.faults)
			want := []string{tc.fails}
			switch name {
			case "is never busy", "calls a full driver sick":
				want = needBusy
			case "breaks after a cancelled upload":
				// A call cancelled right after its request was closed can still be on its way up: a cancelled upload too.
				got = slices.DeleteFunc(got, func(c string) bool { return c == "a_call_cancelled_while_the_engine_runs" })
			}
			if !slices.Equal(got, want) {
				t.Errorf("failed cases %q, want %q alone", got, want)
			}
		})
	}
}
