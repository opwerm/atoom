// Package conformance is the conformance kit of the describe port: the cases a driver of atoom.describe.v1alpha1 is held to,
// through a client of its service (docs/suite.md, record 0071). The kit makes its own pictures and holds the driver to the limits
// its Capabilities name.
//
// What cannot be ordered through the contract (what the model does: declined, unfit, cut, slow, quota, denied, engine) is not
// here: a driver's own tests hold it.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/socket"
)

// Client is the driver under test.
type Client = describev1alpha1connect.DescribeServiceClient

// Dial returns the client of a driver that listens on a UNIX socket.
func Dial(path string) Client {
	return describev1alpha1connect.NewDescribeServiceClient(socket.Client(path), "http://describe", call.ClientOptions()...)
}

// InProcess serves a driver's handler in this process and returns its client and the function that stops it.
func InProcess(path string, h http.Handler) (Client, func()) {
	hc, stop := socket.InProcess(path, h)
	return describev1alpha1connect.NewDescribeServiceClient(hc, "http://describe", call.ClientOptions()...), stop
}

// Options are the settings of a run.
type Options struct {
	// CallTimeout bounds one call; 0 is 2 minutes.
	CallTimeout time.Duration
	// BusyWait is how long a good picture is tried again while the driver says busy, as after a cancelled call; 0 is 10 seconds.
	BusyWait time.Duration
}

// Result is the outcome of one case. Skipped says why the case does not apply to this driver as it was started; a skip is not a pass.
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

// run is one case against one driver.
type run struct {
	ctx    context.Context
	client Client
	caps   *describev1alpha1.CapabilitiesResponse
	o      Options
	err    error
	skip   string
}

// stop ends a case that cannot go on.
type stopped struct{}

func (r *run) errorf(format string, args ...any) {
	r.err = errors.Join(r.err, fmt.Errorf(format, args...))
}

func (r *run) fatalf(format string, args ...any) {
	r.errorf(format, args...)
	panic(stopped{})
}

func (r *run) skipf(format string, args ...any) {
	r.skip = fmt.Sprintf(format, args...)
	panic(stopped{})
}

// Run holds a driver to every case.
func Run(ctx context.Context, c Client, o Options) []Result {
	if o.CallTimeout == 0 {
		o.CallTimeout = 2 * time.Minute
	}
	if o.BusyWait == 0 {
		o.BusyWait = 10 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, o.CallTimeout)
	defer cancel()
	caps, err := c.Capabilities(cctx, connect.NewRequest(&describev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return []Result{{Name: cases[0].name, Err: fmt.Errorf("the call Capabilities: %w", err)}}
	}
	out := make([]Result, 0, len(cases))
	for _, t := range cases {
		r := &run{ctx: ctx, client: c, caps: caps.Msg, o: o}
		func() {
			defer func() {
				if p := recover(); p != nil {
					if _, ours := p.(stopped); !ours {
						panic(p)
					}
				}
			}()
			t.run(r)
		}()
		out = append(out, Result{Name: t.name, Err: r.err, Skipped: r.skip})
	}
	return out
}
