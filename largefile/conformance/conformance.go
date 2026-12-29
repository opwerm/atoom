// Package conformance is the conformance kit of the large file port: the cases a driver of atoom.largefile.v1alpha1 is held to,
// through a client of its service (docs/suite.md, record 0093).
//
// What cannot be seen through the contract (a process that is killed in a write, the memory, what the backend answers) is not here:
// a driver's own tests hold it.
package conformance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/refusal"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	"atoom.id/socket"
)

// Client is the driver under test.
type Client = largefile.Client

// Dial returns the client of a driver that listens on a UNIX socket.
func Dial(path string) Client {
	return largefilev1alpha1connect.NewLargeFileServiceClient(socket.Client(path), "http://largefile", call.ClientOptions()...)
}

// InProcess serves a driver's handler in this process and returns its client and the function that stops it.
func InProcess(path string, h http.Handler) (Client, func()) {
	hc, stop := socket.InProcess(path, h)
	return largefilev1alpha1connect.NewLargeFileServiceClient(hc, "http://largefile", call.ClientOptions()...), stop
}

// DeleteClient is the delete service of the driver under test.
type DeleteClient = largefile.DeleteClient

// DialDelete returns the client of the delete service on a UNIX socket, whether the driver there serves it or not.
func DialDelete(path string) DeleteClient {
	return largefilev1alpha1connect.NewLargeFileDeleteServiceClient(socket.Client(path), "http://largefile", call.ClientOptions()...)
}

// InProcessDelete is [InProcess] for the handler of a delete service.
func InProcessDelete(path string, h http.Handler) (DeleteClient, func()) {
	hc, stop := socket.InProcess(path, h)
	return largefilev1alpha1connect.NewLargeFileDeleteServiceClient(hc, "http://largefile", call.ClientOptions()...), stop
}

// Options are the settings of a run.
type Options struct {
	// CallTimeout bounds one call; 0 is 2 minutes.
	CallTimeout time.Duration
	// Delete is a client of the delete service where the files of the driver are, whether it is served there or not. nil: the cases
	// of deleting are skipped.
	Delete DeleteClient
	// Deletes says that the host asked the driver for its delete service. Without it every delete must be refused.
	Deletes bool
	// Lock puts the file of a path of the port under a lock of the store, so that it cannot be deleted. nil says that the driver
	// cannot show "locked", and that case is skipped.
	Lock func(ctx context.Context, path string) error
}

// Result is the outcome of one case.
type Result struct {
	Name string
	Err  error
	// Skipped, when not empty, says why the case did not run.
	Skipped string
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
	max    uint64
	// prefix is the case's own: the names of its files start with it.
	prefix  string
	err     error
	o       Options
	skipped string
}

// stopped ends a case that cannot go on.
type stopped struct{}

// skip ends a case that this run cannot hold the driver to.
func (r *run) skip(why string) {
	r.skipped = why
	panic(stopped{})
}

func (r *run) errorf(format string, args ...any) {
	r.err = errors.Join(r.err, fmt.Errorf(format, args...))
}

func (r *run) fatalf(format string, args ...any) {
	r.errorf(format, args...)
	panic(stopped{})
}

// Run holds a driver to every case. Each run writes under a new prefix, so that a store that keeps its files can be run again.
func Run(ctx context.Context, c Client, o Options) []Result {
	if o.CallTimeout == 0 {
		o.CallTimeout = 2 * time.Minute
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	base := "conformance-" + hex.EncodeToString(rnd[:]) + "/"
	cctx, cancel := context.WithTimeout(ctx, o.CallTimeout)
	caps, err := c.Capabilities(cctx, connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
	cancel()
	if err != nil {
		return []Result{{Name: cases[0].name, Err: fmt.Errorf("the call Capabilities: %w", err)}}
	}
	out := make([]Result, 0, len(cases))
	for i, t := range cases {
		r := &run{client: c, o: o, max: caps.Msg.GetMaxFileBytes(), prefix: fmt.Sprintf("%s%02d/", base, i)}
		func() {
			cctx, cancel := context.WithTimeout(ctx, o.CallTimeout)
			defer cancel()
			r.ctx = cctx
			defer func() {
				if p := recover(); p != nil {
					if _, ours := p.(stopped); !ours {
						panic(p)
					}
				}
			}()
			t.run(r)
		}()
		out = append(out, Result{Name: t.name, Err: r.err, Skipped: r.skipped})
	}
	return out
}

// refused holds err to the refusal of that code and reason, and its text to hold none of the values.
func (r *run) refused(what string, err error, code connect.Code, reason string) {
	got, _ := refusal.Reason(err)
	if err == nil || connect.CodeOf(err) != code || got != reason {
		r.errorf("%s: %v; want %v with the reason %q", what, err, code, reason)
	}
}
