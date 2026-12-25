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
		"default": {plain.DefaultLimits(), []string{"a_large_answer_arrives_whole"}},
		"large":   {large, nil},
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

// faults are what a deliberately wrong driver does, each between the test driver and its caller.
type faults struct {
	stream func(convert.Stream) convert.Stream
	// answer changes an outcome.
	answer func(*convertv1alpha1.ConvertResponse, error) (*convertv1alpha1.ConvertResponse, error)
	// drained runs when all of the request was read and before the answer goes out; its error replaces the answer.
	drained func(context.Context) error
	// before runs before a call; its error is the answer.
	before func() error
}

type wrong struct {
	*plain.Driver
	f faults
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
	res, err := w.Serve(ctx, end)
	if w.f.drained != nil && end.whole {
		if derr := w.f.drained(ctx); derr != nil {
			return nil, derr
		}
	}
	if w.f.answer != nil {
		res, err = w.f.answer(res, err)
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// ending notes that a request came whole: its stream ended with no error.
type ending struct {
	convert.Stream
	whole bool
}

func (e *ending) Receive() bool {
	ok := e.Stream.Receive()
	if !ok && e.Err() == nil {
		e.whole = true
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
	path, h := convertv1alpha1connect.NewConvertServiceHandler(wrong{d, f}, codec.HandlerOptions()...)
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

// replay is a stream of messages that were read before.
type replay struct {
	msgs []*convertv1alpha1.ConvertRequest
	msg  *convertv1alpha1.ConvertRequest
	err  error
}

func (r *replay) Receive() bool {
	if len(r.msgs) == 0 {
		return false
	}
	r.msg, r.msgs = r.msgs[0], r.msgs[1:]
	return true
}
func (r *replay) Msg() *convertv1alpha1.ConvertRequest { return r.msg }
func (r *replay) Err() error                           { return r.err }

// forgiving takes a file that is shorter than it was said to be.
func forgiving(s convert.Stream) convert.Stream {
	r := &replay{}
	var n uint64
	for s.Receive() {
		r.msgs = append(r.msgs, s.Msg())
		n += uint64(len(s.Msg().GetChunk()))
	}
	r.err = s.Err()
	if len(r.msgs) > 0 {
		if src := r.msgs[0].GetSource(); src != nil && n > 0 && n < src.GetSize() {
			src.Size = n
		}
	}
	return r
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
	broken func()
}

func (s spy) Receive() bool {
	ok := s.Stream.Receive()
	if ok && s.seen != nil {
		s.seen.add(s.Msg().GetChunk())
	}
	if !ok && s.Err() != nil && s.broken != nil {
		s.broken()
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
				return nil, convert.Refuse(reason, seen.text())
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
			return spy{Stream: s, broken: func() { broken.Store(true) }}
		},
		before: func() error {
			if broken.Swap(false) {
				return convert.Refuse(convert.ReasonEngine, "")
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
			return convert.Refuse(convert.ReasonEngine, "")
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
			err = convert.Refuse(to, "")
		}
		return res, err
	}}
}

// Every wrong driver fails in the case that is meant for its fault, and in no other.
func TestAWrongDriverFailsInItsCase(t *testing.T) {
	large := plain.DefaultLimits()
	large.TextBytes, large.Pages = 6<<20, 100
	for name, tc := range map[string]struct {
		limits *convertv1alpha1.Limits
		faults faults
		fails  string
	}{
		"accepts fewer bytes than size": {nil, faults{stream: forgiving}, "request_with_fewer_bytes_than_size"},
		"quotes the file in a refusal":  {nil, quoting(), "no_refusal_holds_a_word_of_the_file"},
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
			if got := failures(t, limits, tc.faults); !slices.Equal(got, []string{tc.fails}) {
				t.Errorf("failed cases %q, want %q alone", got, tc.fails)
			}
		})
	}
}
