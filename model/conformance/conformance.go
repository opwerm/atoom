// Package conformance is the conformance kit of the model port: the cases a driver of atoom.model.v1alpha1 is held to, through a
// client of its service (docs/suite.md, record 0069).
//
// No case needs a model. The kit brings a stand-in for the service ([standin.Server]); the driver under test is started with the
// stand-in's address, and a mark in the material of each task tells the stand-in what to do.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/model"
	"atoom.id/model/conformance/standin"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/gen/atoom/model/v1alpha1/modelv1alpha1connect"
	"atoom.id/socket"
)

// Client is the driver under test.
type Client = modelv1alpha1connect.ModelServiceClient

// Dial returns the client of a driver that listens on a UNIX socket.
func Dial(path string) Client {
	return modelv1alpha1connect.NewModelServiceClient(socket.Client(path), "http://model", call.ClientOptions()...)
}

// InProcess serves a driver's handler in this process and returns its client and the function that stops it.
func InProcess(path string, h http.Handler) (Client, func()) {
	hc, stop := socket.InProcess(path, h)
	return modelv1alpha1connect.NewModelServiceClient(hc, "http://model", call.ClientOptions()...), stop
}

// Options are the settings of a run.
type Options struct {
	// Stand is the stand-in the driver was started against; required. The driver must reach nothing else.
	Stand *standin.Server
	// Token is the bearer token the driver was started with; "" is none.
	Token string
	// CallTimeout bounds one call; 0 is 2 minutes.
	CallTimeout time.Duration
	// MaxWall is the largest wall_ms of a driver for which the case of a stalled service runs; 0 is 20 seconds.
	MaxWall time.Duration
}

// Result is the outcome of one case. Skipped says why the case, or a part of it, does not apply to this driver as it was started; a
// skip is not a pass.
type Result struct {
	Name    string
	Skipped string
	Err     error
}

// Cases are the names of the cases, in their order.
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

// Run holds a driver to every case. The calls go one after another.
func Run(ctx context.Context, c Client, o Options) []Result {
	if o.CallTimeout == 0 {
		o.CallTimeout = 2 * time.Minute
	}
	if o.MaxWall == 0 {
		o.MaxWall = 20 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, o.CallTimeout)
	defer cancel()
	caps, err := c.Capabilities(cctx, connect.NewRequest(&modelv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return []Result{{Name: cases[0].name, Err: fmt.Errorf("the call Capabilities: %w", err)}}
	}
	if o.Stand == nil {
		return []Result{{Name: cases[0].name, Err: errors.New("the kit needs the stand-in the driver was started against")}}
	}
	var out []Result
	for _, tc := range cases {
		r := &run{ctx: ctx, c: c, o: o, caps: caps.Msg}
		out = append(out, r.do(tc))
	}
	return out
}

// errStop ends a case that cannot go on.
var errStop = errors.New("stop")

type run struct {
	ctx  context.Context
	c    Client
	o    Options
	caps *modelv1alpha1.CapabilitiesResponse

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

const (
	instructions = "Say what you see, in one line."
	version      = "kit-1"
)

// request starts a question the driver must take: the widest reach, every region it states, and a modest token limit.
func (r *run) request() *model.Request {
	return model.NewRequest(instructions, version, min(100, r.caps.GetLimits().GetOutputTokens()), modelv1alpha1.Reach_REACH_HOSTED)
}

// marked is a question whose material holds one mark.
func (r *run) marked(b standin.Behaviour, content string) *model.Request {
	return r.request().Text(standin.Mark(b, content))
}

// outcome is one call and what the stand-in got of it.
type outcome struct {
	res  *modelv1alpha1.GenerateResponse
	err  error
	seen []*standin.Seen
}

func (r *run) send(q *model.Request) outcome {
	before := r.o.Stand.Count()
	ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
	defer cancel()
	res, err := model.Send(ctx, r.c, q)
	return outcome{res: res, err: err, seen: r.o.Stand.Since(before)}
}

// answered holds a call to an answer after exactly one request.
func (r *run) answered(what string, c outcome) (*modelv1alpha1.GenerateResponse, *standin.Seen) {
	if c.err != nil {
		r.fatalf("%s: %w", what, c.err)
	}
	if len(c.seen) != 1 {
		r.fatalf("%s: %d requests to the service, want 1", what, len(c.seen))
	}
	return c.res, c.seen[0]
}

// codes are the codes the contract gives the reasons. The kit states them itself and takes nothing from a driver's helpers.
var codes = map[string]connect.Code{
	"bound": connect.CodeFailedPrecondition, "kind": connect.CodeFailedPrecondition, "broken": connect.CodeFailedPrecondition,
	"reach": connect.CodeFailedPrecondition, "cut": connect.CodeFailedPrecondition, "declined": connect.CodeFailedPrecondition,
	"unfit": connect.CodeAborted, "slow": connect.CodeDeadlineExceeded, "quota": connect.CodeResourceExhausted,
	"busy": connect.CodeResourceExhausted, "denied": connect.CodePermissionDenied, "engine": connect.CodeUnavailable,
	"schema": connect.CodeInvalidArgument,
}

// refused holds an error to the reason and its code.
func (r *run) refused(what string, err error, want string) {
	if err == nil {
		r.errorf("%s: answered, want the refusal %s", what, want)
		return
	}
	got, _ := refusal.Reason(err)
	if got != want {
		r.errorf("%s: %s with the reason %q, want the reason %s", what, connect.CodeOf(err), got, want)
		return
	}
	if code := codes[want]; connect.CodeOf(err) != code {
		r.errorf("%s: reason %s with the code %s, want %s", what, got, connect.CodeOf(err), code)
	}
}

// unsent holds a call to a refusal with nothing sent and no Attempt.
func (r *run) unsent(what string, c outcome, want string) {
	r.refused(what, c.err, want)
	if len(c.seen) != 0 {
		r.errorf("%s: %d requests to the service, want none", what, len(c.seen))
	}
	if _, ok := model.AttemptOf(c.err); ok {
		r.errorf("%s: an Attempt, though nothing was sent", what)
	}
}

// sent holds a call to a refusal after exactly one request, with an Attempt that names the engine and the build.
func (r *run) sent(what string, c outcome, want string) *modelv1alpha1.Attempt {
	r.refused(what, c.err, want)
	if len(c.seen) != 1 {
		r.errorf("%s: %d requests to the service, want 1", what, len(c.seen))
	}
	a, ok := model.AttemptOf(c.err)
	if !ok {
		r.errorf("%s: no Attempt, though the request was sent", what)
		return nil
	}
	if a.GetBuild() != r.caps.GetBuild() || a.GetEngine().GetModel() != r.caps.GetEngine().GetModel() || a.GetEngine().GetInstructions() != version {
		r.errorf("%s: the Attempt names the engine %v and the build %q", what, a.GetEngine(), a.GetBuild())
	}
	return a
}

// works holds the driver to answering a good question. A call that was given up keeps its place until the driver saw that its
// caller is gone, so the question is asked again for a while as long as the answer is busy.
func (r *run) works(after string) {
	c := r.send(r.marked(standin.OK, "still here"))
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); c = r.send(r.marked(standin.OK, "still here")) {
		if _, reason := model.Classify(c.err); reason != "busy" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	switch {
	case c.err != nil:
		r.fatalf("a good question %s: %w", after, c.err)
	case c.res.GetText() != "still here":
		r.fatalf("a good question %s: the answer %q", after, c.res.GetText())
	}
}

// holds says whether the text of an error, or of a detail of it, holds word.
func holds(err error, word string) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), word) {
		return true
	}
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		for _, d := range cerr.Details() {
			if v, derr := d.Value(); derr == nil && strings.Contains(fmt.Sprint(v), word) {
				return true
			}
		}
		for _, h := range cerr.Meta() {
			if strings.Contains(strings.Join(h, " "), word) {
				return true
			}
		}
	}
	return false
}
