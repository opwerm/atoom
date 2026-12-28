// Package conformance is the conformance kit of the embed port: the cases a driver of atoom.embed.v1alpha1 is held to, through a
// client of its service (docs/suite.md, record 0078). The kit makes its own texts and holds the driver to the limits its
// Capabilities name.
//
// What cannot be ordered through the contract (what the server does: a failed request, loading, quota, a vector of zeros, the wall
// time) is not here: the tests of the library atoom.id/embed and a driver's own tests hold it.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/socket"
)

// Client is the driver under test.
type Client = embedv1alpha1connect.EmbedServiceClient

// Dial returns the client of a driver that listens on a UNIX socket.
func Dial(path string) Client {
	return embedv1alpha1connect.NewEmbedServiceClient(socket.Client(path), "http://embed", call.ClientOptions()...)
}

// InProcess serves a driver's handler in this process and returns its client and the function that stops it.
func InProcess(path string, h http.Handler) (Client, func()) {
	hc, stop := socket.InProcess(path, h)
	return embedv1alpha1connect.NewEmbedServiceClient(hc, "http://embed", call.ClientOptions()...), stop
}

// Options are the settings of a run.
type Options struct {
	// CallTimeout bounds one call; 0 is 2 minutes.
	CallTimeout time.Duration
	// BusyWait is how long a good call is tried again while the driver says busy, as after a cancelled call; 0 is 10 seconds.
	BusyWait time.Duration
	// FailedCheck says that the driver was started with reference vectors that its server does not give: only the capabilities and
	// the denial are held.
	FailedCheck bool
	// FailedPictureCheck says the same of the reference pictures: the capabilities and the denial of pictures are held, and the
	// cases of texts run as ever.
	FailedPictureCheck bool
}

// Result is the outcome of one case. Skipped says why the case does not apply to this driver as it was started; a skip is not a pass.
type Result struct {
	Name    string
	Skipped string
	Err     error
}

// Cases are the names of the cases, in their order.
func Cases() (names []string) {
	for _, c := range allCases() {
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
	caps   *embedv1alpha1.CapabilitiesResponse
	o      Options
	err    error
	skip   string
}

// stopped ends a case that cannot go on.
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

func (r *run) capabilities() (*embedv1alpha1.CapabilitiesResponse, error) {
	ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
	defer cancel()
	res, err := r.client.Capabilities(ctx, connect.NewRequest(&embedv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return nil, fmt.Errorf("the call Capabilities: %w", err)
	}
	return res.Msg, nil
}

// Run holds a driver to every case.
func Run(ctx context.Context, c Client, o Options) []Result {
	if o.CallTimeout == 0 {
		o.CallTimeout = 2 * time.Minute
	}
	if o.BusyWait == 0 {
		o.BusyWait = 10 * time.Second
	}
	first := &run{ctx: ctx, client: c, o: o}
	caps, err := first.capabilities()
	if err != nil {
		return []Result{{Name: cases[0].name, Err: err}}
	}
	// One call first, so that the server has answered and space_check says what it found. The cases judge the outcome.
	first.caps = caps
	_, _ = first.send(first.request(document, "a first text"))
	sees := len(caps.GetPictureTypes()) > 0
	if sees {
		data := drawn(64, 48, mediaPNG)
		_, _ = first.sendPicture(first.source(data, mediaPNG), data)
	}
	if after, err := first.capabilities(); err == nil {
		caps = after
	}
	failed := caps.GetSpaceCheck() == embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED
	failedPictures := caps.GetPictureCheck() == embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED
	all := allCases()
	out := make([]Result, 0, len(all))
	for i, t := range all {
		r := &run{ctx: ctx, client: c, caps: caps, o: o}
		func() {
			defer func() {
				if p := recover(); p != nil {
					if _, ours := p.(stopped); !ours {
						panic(p)
					}
				}
			}()
			picture := slices.ContainsFunc(pictureCases, func(p testCase) bool { return p.name == t.name })
			switch {
			case (failed || o.FailedCheck) && i != 0 && t.name != failedCase:
				r.skipf("the space check failed: every call is denied")
			case picture && !sees:
				r.skipf("the driver takes no pictures")
			case picture && (failedPictures || o.FailedPictureCheck) && t.name != failedPictureCase:
				r.skipf("the picture check failed: every picture is denied")
			}
			t.run(r)
		}()
		out = append(out, Result{Name: t.name, Err: r.err, Skipped: r.skip})
	}
	return out
}
