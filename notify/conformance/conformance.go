// Package conformance is the conformance kit of the notify port: the cases a driver of atoom.notify.v1alpha1 is held to, through a
// client of its service (record 0073). The driver is started with the kit's configuration ([Config]), and the kit reads what the
// provider was given, and makes the provider refuse or stay silent, through a [Sink] that stands for it.
//
// What cannot be ordered through the contract (the expected template, the heartbeat, a restart) is not here: the library's own tests
// hold it.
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
	"atoom.id/notify/gen/atoom/notify/v1alpha1/notifyv1alpha1connect"
	"atoom.id/socket"
)

// Client is the driver under test.
type Client = notifyv1alpha1connect.NotifyServiceClient

// Dial returns the client of a driver that listens on a UNIX socket.
func Dial(path string) Client {
	return notifyv1alpha1connect.NewNotifyServiceClient(socket.Client(path), "http://notify", call.ClientOptions()...)
}

// InProcess serves a driver's handler in this process and returns its client and the function that stops it. The handler's caller is
// named by the driver's own option: there is no socket to name it.
func InProcess(path string, h http.Handler) (Client, func()) {
	hc, stop := socket.InProcess(path, h)
	return notifyv1alpha1connect.NewNotifyServiceClient(hc, "http://notify", call.ClientOptions()...), stop
}

// Delivery is one message the provider was given.
type Delivery struct {
	To   []string `json:"to"`
	Text string   `json:"text"`
}

// Behaviour is what the provider does with the next message.
type Behaviour string

// The behaviours.
const (
	Accept Behaviour = "accept"
	Silent Behaviour = "silent" // takes the message and sends no reply
	Denied Behaviour = "denied"
	Engine Behaviour = "engine" // fails before it takes the message
	Quota  Behaviour = "quota"
)

// ErrUnsupported says that a sink cannot make its provider behave so; the case that needs it is skipped.
var ErrUnsupported = errors.New("conformance: the sink cannot do that")

// Sink stands for the provider of the driver under test.
type Sink interface {
	// Taken is every message the provider was given, in order, the silently taken ones too.
	Taken(ctx context.Context) ([]Delivery, error)
	// Next sets what happens to the next message, once.
	Next(ctx context.Context, b Behaviour) error
}

// Options are the settings of a run.
type Options struct {
	// Setup is that of the configuration the driver was started with.
	Setup Setup
	Sink  Sink
	// CallTimeout bounds one call; 0 is 1 minute.
	CallTimeout time.Duration
}

// Result is the outcome of one case. Skipped says why the case does not apply; a skip is not a pass.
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

// errStop ends a case that cannot go on.
var errStop = errors.New("stop")

type run struct {
	ctx     context.Context
	c       Client
	o       Options
	id      string // makes the keys of this run its own
	n       int
	errs    []error
	skipped string
}

// Run holds a driver to every case, one after the other. The driver's limits of one destination are used up by one case, so a driver
// is started anew for each run.
func Run(ctx context.Context, c Client, o Options) []Result {
	if o.CallTimeout == 0 {
		o.CallTimeout = time.Minute
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	out := make([]Result, 0, len(cases))
	for i, tc := range cases {
		r := &run{ctx: ctx, c: c, o: o, id: fmt.Sprintf("kit-%s-%d", hex.EncodeToString(b[:]), i)}
		out = append(out, r.do(tc))
	}
	return out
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

func (r *run) callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.ctx, r.o.CallTimeout)
}

// code is the Connect code of err.
func code(err error) connect.Code { return connect.CodeOf(err) }
