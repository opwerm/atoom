// Package conformance is the conformance kit of the convert port: the cases a driver of atoom.convert.v1alpha1 is held to, through a
// client of its service (docs/suite.md, record 0068). The kit makes its own test files, one maker ([Files]) for each media type, and
// holds the driver to the limits its Capabilities name.
//
// What cannot be ordered through the contract (slow, killed, engine) is not here: a driver's own tests hold it.
package conformance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/socket"
)

// Client is the driver under test.
type Client = convertv1alpha1connect.ConvertServiceClient

// Dial returns the client of a driver that listens on a UNIX socket, with the read limit raised to the largest answer a driver may
// give.
func Dial(path string) Client {
	return convertv1alpha1connect.NewConvertServiceClient(socket.Client(path), "http://convert", clientOptions()...)
}

// InProcess serves a driver's handler in this process and returns its client and the function that stops it.
func InProcess(path string, h http.Handler) (Client, func()) {
	hc, stop := socket.InProcess(path, h)
	return convertv1alpha1connect.NewConvertServiceClient(hc, "http://convert", clientOptions()...), stop
}

func clientOptions() []connect.ClientOption {
	limit := max(convert.ClientReadLimit(convert.MaxTextBytes), convert.DrawReadLimit(convert.MaxDrawBytes))
	return append(call.ClientOptions(), connect.WithReadMaxBytes(limit))
}

// Options are the settings of a run.
type Options struct {
	// Files make the test files, one for each media type the driver may declare. None means [Plain] alone.
	Files []Files
	// CallTimeout bounds one call; 0 is 2 minutes.
	CallTimeout time.Duration
	// BusyWait is how long a good file is tried again while the driver says busy, as after a cancelled call; 0 is 10 seconds.
	BusyWait time.Duration
}

// MinTextBytes is the smallest text_bytes the kit can judge a driver with: its files of known words need room for three pieces and
// what each piece counts ([convert.PieceBytes]).
const MinTextBytes = 1 << 10

// Result is the outcome of one case. Skipped says why the case does not apply to this driver as it was started; a skip is not a pass.
type Result struct {
	Name    string
	Skipped string
	Err     error
}

// Cases are the names of the cases every driver is held to, in their order; see [DrawCases] for a driver with drawing.
func Cases() (names []string) {
	for _, c := range cases {
		names = append(names, c.name)
	}
	return names
}

type testCase struct {
	name string
	run  func(*run)
}

// Run holds a driver to every case, for every media type it declares. When there is more than one, the media type follows the name of
// the case in brackets.
func Run(ctx context.Context, c Client, o Options) []Result {
	if len(o.Files) == 0 {
		o.Files = []Files{Plain()}
	}
	if o.CallTimeout == 0 {
		o.CallTimeout = 2 * time.Minute
	}
	if o.BusyWait == 0 {
		o.BusyWait = 10 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, o.CallTimeout)
	defer cancel()
	caps, err := c.Capabilities(cctx, connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return []Result{{Name: cases[0].name, Err: fmt.Errorf("the call Capabilities: %w", err)}}
	}
	if n := caps.Msg.GetLimits().GetTextBytes(); n > 0 && n < MinTextBytes {
		return []Result{{Name: cases[0].name, Err: fmt.Errorf("the kit needs a text_bytes of at least %d, the driver has %d", MinTextBytes, n)}}
	}
	var makers []Files
	var missing []string
	for _, mt := range caps.Msg.GetMediaTypes() {
		found := false
		for _, f := range o.Files {
			if f.MediaType() == mt {
				makers, found = append(makers, f), true
				break
			}
		}
		if !found {
			missing = append(missing, mt)
		}
	}
	if len(makers) == 0 {
		return []Result{{Name: cases[0].name, Err: fmt.Errorf("the kit makes files of none of the declared media types %q", caps.Msg.GetMediaTypes())}}
	}
	var out []Result
	all := cases
	if caps.Msg.GetDrawing() != nil {
		all = slices.Concat(cases, drawCases)
	}
	for _, f := range makers {
		for _, tc := range all {
			r := &run{ctx: ctx, c: c, o: o, caps: caps.Msg, files: f, missing: missing}
			res := r.do(tc)
			if len(makers) > 1 {
				res.Name += " [" + f.MediaType() + "]"
			}
			out = append(out, res)
		}
	}
	return out
}

// errStop ends a case that cannot go on.
var errStop = errors.New("stop")

// run is one case at work.
type run struct {
	ctx     context.Context
	c       Client
	o       Options
	caps    *convertv1alpha1.CapabilitiesResponse
	files   Files
	missing []string // declared media types with no maker

	mu      sync.Mutex
	errs    []error
	skipped string
}

func (r *run) do(tc testCase) (res Result) {
	res.Name = tc.name
	defer func() {
		switch p := recover(); p {
		case nil, errStop:
		default:
			panic(p)
		}
		res.Skipped, res.Err = r.skipped, errors.Join(r.errs...)
	}()
	tc.run(r)
	return res
}

func (r *run) errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.errs) < 12 {
		r.errs = append(r.errs, fmt.Errorf(format, args...))
	}
}

func (r *run) fatalf(format string, args ...any) {
	r.errorf(format, args...)
	panic(errStop)
}

func (r *run) skip(why string) {
	r.skipped = why
	panic(errStop)
}

// made is what a maker returned.
func made[T any](r *run) func(T, error) T {
	return func(v T, err error) T {
		if err != nil {
			r.fatalf("the kit cannot make its file: %w", err)
		}
		return v
	}
}

func (r *run) file(texts ...string) File {
	return made[File](r)(r.files.Text(texts))
}

func (r *run) callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.ctx, r.o.CallTimeout)
}

func (r *run) source(size int) *convertv1alpha1.Source {
	return &convertv1alpha1.Source{
		Size: uint64(size), MediaType: r.files.MediaType(), //nolint:gosec // a length
		AllowedReach: r.caps.GetData().GetReach(),
	}
}

func isBusy(err error) bool {
	_, reason := convert.Classify(err)
	return reason == convert.ReasonBusy
}

// patiently tries a call again while the driver says busy.
func (r *run) patiently(call func() (*convertv1alpha1.ConvertResponse, error)) (*convertv1alpha1.ConvertResponse, error) {
	end := time.Now().Add(r.o.BusyWait)
	for {
		res, err := call()
		if !isBusy(err) || time.Now().After(end) {
			return res, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// send converts data as a good host does.
func (r *run) send(data []byte) (*convertv1alpha1.ConvertResponse, error) {
	return r.patiently(func() (*convertv1alpha1.ConvertResponse, error) {
		ctx, cancel := r.callContext()
		defer cancel()
		return convert.Send(ctx, r.c, r.source(len(data)), reader(data))
	})
}

// good converts data, which must give an answer.
func (r *run) good(what string, data []byte) *convertv1alpha1.ConvertResponse {
	res, err := r.send(data)
	if err != nil {
		r.fatalf("%s: %w", what, err)
	}
	return res
}

// works holds the driver to reading a good file.
func (r *run) works(after string) {
	const word = "afterwards"
	res, err := r.send(r.file(word).Data)
	switch {
	case err != nil:
		r.fatalf("a good file %s: %w", after, err)
	case !strings.Contains(allText(res), word):
		r.fatalf("a good file %s: its word is not in the answer", after)
	}
}

// raw sends exactly these messages and takes the answer, trying again while the driver says busy.
func (r *run) raw(msgs ...*convertv1alpha1.ConvertRequest) (*convertv1alpha1.ConvertResponse, error) {
	return r.patiently(func() (*convertv1alpha1.ConvertResponse, error) {
		ctx, cancel := r.callContext()
		defer cancel()
		stream := r.c.Convert(ctx)
		for _, m := range msgs {
			if stream.Send(m) != nil {
				break // the answer says why
			}
		}
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	})
}

func sourceMessage(s *convertv1alpha1.Source) *convertv1alpha1.ConvertRequest {
	return &convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Source{Source: s}}
}

func chunkMessage(b []byte) *convertv1alpha1.ConvertRequest {
	return &convertv1alpha1.ConvertRequest{Content: &convertv1alpha1.ConvertRequest_Chunk{Chunk: b}}
}

// codes are the codes the contract gives the reasons. The kit states them itself and takes nothing from a driver's helpers.
var codes = map[string]connect.Code{
	convert.ReasonBound: connect.CodeFailedPrecondition, convert.ReasonKind: connect.CodeFailedPrecondition,
	convert.ReasonEncrypted: connect.CodeFailedPrecondition, convert.ReasonBroken: connect.CodeFailedPrecondition,
	convert.ReasonSlow: connect.CodeDeadlineExceeded, convert.ReasonKilled: connect.CodeAborted,
	convert.ReasonBusy: connect.CodeResourceExhausted, convert.ReasonEngine: connect.CodeUnavailable,
	convert.ReasonSchema: connect.CodeInvalidArgument, convert.ReasonReach: connect.CodeFailedPrecondition,
	convert.ReasonDeclined: connect.CodeFailedPrecondition, convert.ReasonQuota: connect.CodeResourceExhausted,
	convert.ReasonDenied: connect.CodePermissionDenied,
}

// refused holds a call to a refusal of one of the reasons, with the code the contract gives it.
func (r *run) refused(what string, err error, reasons ...string) {
	if err == nil {
		r.errorf("%s: answered, want a refusal %s", what, strings.Join(reasons, " or "))
		return
	}
	got, _ := refusal.Reason(err)
	for _, want := range reasons {
		if got == want {
			if code := codes[want]; connect.CodeOf(err) != code {
				r.errorf("%s: reason %s with the code %s, want %s", what, got, connect.CodeOf(err), code)
			}
			return
		}
	}
	r.errorf("%s: %s with the reason %q, want the reason %s", what, connect.CodeOf(err), got, strings.Join(reasons, " or "))
}

func allText(res *convertv1alpha1.ConvertResponse) string {
	var b strings.Builder
	for _, p := range res.GetPieces() {
		b.WriteString(p.GetText())
		b.WriteByte('\n')
	}
	return b.String()
}

// marker is a made-up word that is found in no honest refusal.
func marker() string {
	const letters = "bcdfghjklmnpqrtvwxz"
	var b [16]byte
	_, _ = rand.Read(b[:])
	for i, v := range b {
		b[i] = letters[int(v)%len(letters)]
	}
	return string(b[:])
}
