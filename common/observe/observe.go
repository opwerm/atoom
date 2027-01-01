// Package observe is the hook for the telemetry of a host: every call of a port is told to one [Observer] of the process, with no
// telemetry library behind it. The standard library is all it needs.
//
// A host connects its observer once, at start:
//
//	observe.Set(o, func() { slog.Error("the observer panicked and is switched off") })
//
// Calls are seen at one place on each side: codec.HandlerOptions for the handler of a driver and call.ClientOptions for the generated
// client of a host, unary and streams. The observer's interceptor is the outermost one, so what a host's own interceptors refuse is
// seen too. What never reaches an interceptor is not seen: a request that the codec cannot read, and a call that the socket guard
// refuses. Without an observer nothing happens: nothing is allocated and nothing is measured.
//
// A driver in the process of its host is counted once, on the side of the client: socket.InProcess marks the context of its server with
// [Silence]. Over a real socket both sides are seen, also in one process.
//
// A server's call ends when its handler returns. A unary call of a client ends when its answer is there. A stream of a client ends at
// the first of: Receive returns an error or io.EOF; CloseResponse. A stream that its caller never reads to its end and never closes
// does not end here either: nothing waits for it, and its func is never called. A canceled context alone does not end it. An observer
// must not need the end to free what it holds.
//
// # The outcome
//
// [Outcome.Code] is the word of the Connect code ("canceled", "not_found", ...), "" for a call that succeeded. [Outcome.Reason] is the
// reason of the Refusal detail: a word of the closed list, "other" for a word that is not in it, so that a peer can never make a new
// word, and "" when there is none. [Outcome.Result] follows from the two:
//
//   - ok: no error.
//   - conflict: already_exists, and aborted (the failed version check of the store port), except aborted with the reason killed or
//     unfit: there an engine or a model failed, and nothing was in the way of the call.
//   - not_found: not_found.
//   - error: everything else.
//
// The words are in common/testdata/observe.json, which the tests hold the code to.
package observe

import (
	"context"
	"sync/atomic"
)

// Side says which side of a call is observed.
type Side uint8

// The sides of a call.
const (
	Server Side = iota
	Client
)

// String returns "server" or "client".
func (s Side) String() string {
	if s == Client {
		return "client"
	}
	return "server"
}

// Op is one call, as it starts.
type Op struct {
	Side      Side
	Procedure string // "atoom.store.v1alpha1.ItemService/Get", with no leading slash
	Stream    bool
}

// Result is how a call ended, in four words.
type Result uint8

// The results of a call.
const (
	OK Result = iota
	Conflict
	NotFound
	Failed
)

// String returns "ok", "conflict", "not_found" or "error".
func (r Result) String() string {
	switch r {
	case OK:
		return "ok"
	case Conflict:
		return "conflict"
	case NotFound:
		return "not_found"
	default:
		return "error"
	}
}

// Outcome is how a call ended.
type Outcome struct {
	Result Result
	Code   string // the Connect code word, "" when ok
	Reason string // a known reason word, "other" for an unknown one, "" for none
	// UnknownField is set on the server's side of a request refused for a name its contract does not declare (the reason
	// "unknown_name", record 0104): the field_path of the refusal, which is a place and at most a name or a number, never a value,
	// and at most 256 bytes. It is "" when the refusal has none. A caller chooses the name, so a host that counts by it bounds the
	// number of names it keeps.
	UnknownField string
}

// Classify returns the outcome of a call from the word of its Connect code, "" when it succeeded, and the reason of its Refusal detail
// as it came, "" when it has none.
func Classify(code, reason string) Outcome {
	if code == "" {
		return Outcome{}
	}
	o := Outcome{Result: Failed, Code: code, Reason: word(reason)}
	switch {
	case code == "not_found":
		o.Result = NotFound
	case code == "already_exists", code == "aborted" && reason != "killed" && reason != "unfit":
		o.Result = Conflict
	}
	return o
}

// Observer is what a host connects. Every method returns at once, never fails and never blocks, and is safe to call from many
// goroutines.
type Observer interface {
	// Start begins one call. The context it returns goes on to what the call does, and the func it returns ends the call: it is called
	// at most once, and may be nil.
	Start(ctx context.Context, op Op) (context.Context, func(Outcome))
}

// Propagator is what an Observer may also be: it carries the trace of a call in the traceparent header of W3C Trace Context. The
// interceptors of this module hand it that one value, and never tracestate or baggage. Its methods keep the rules of [Observer].
type Propagator interface {
	// Incoming gets the value that came with a server's call, before Start, and returns the context with the trace of the caller, or
	// ctx unchanged. inProcess says that the caller is this process: the context is marked with [Silence].
	Incoming(ctx context.Context, traceparent string, inProcess bool) context.Context
	// Outgoing returns the value for a client's call whose context is ctx, the one Start returned, or "" for none.
	Outgoing(ctx context.Context) string
}

type installed struct {
	o      Observer
	broken func()
	off    atomic.Bool // the observer panicked
}

var current atomic.Pointer[installed]

// Set connects the observer of the process, once at start; a nil o connects none. An observer that panics is switched off for the rest
// of the run, and broken, when it is not nil, is called once, without the value of the panic. The call that was observed goes on as if
// nothing happened. restore puts back what was there before; it is for tests.
func Set(o Observer, broken func()) (restore func()) {
	var next *installed
	if o != nil {
		next = &installed{o: o, broken: broken}
	}
	previous := current.Swap(next)
	return func() { current.Store(previous) }
}

type silentKey struct{}

// Silence returns ctx marked as that of a server that this process itself calls: a server's call below it is not observed, and a
// [Propagator] trusts its caller. A client's call is observed as ever.
func Silence(ctx context.Context) context.Context {
	return context.WithValue(ctx, silentKey{}, true)
}

// Start tells the observer of a call that begins. The interceptors of codec.HandlerOptions and call.ClientOptions call it, and a host
// that reaches a port in another way may. The func it returns is nil when nothing observes the call; else it ends the call, and only its
// first use counts.
func Start(ctx context.Context, op Op) (context.Context, func(Outcome)) {
	in := current.Load()
	if in == nil || in.off.Load() || (op.Side == Server && ctx.Value(silentKey{}) != nil) {
		return ctx, nil
	}
	return in.start(ctx, op)
}

func (in *installed) start(ctx context.Context, op Op) (out context.Context, done func(Outcome)) {
	out = ctx
	defer in.recovered()
	next, end := in.o.Start(ctx, op)
	if next != nil {
		out = next
	}
	if end == nil {
		return out, nil
	}
	var ended atomic.Bool
	return out, func(o Outcome) {
		if ended.Swap(true) || in.off.Load() {
			return
		}
		defer in.recovered()
		end(o)
	}
}

// propagator is the observer as a Propagator, or nil.
func propagator() (*installed, Propagator) {
	in := current.Load()
	if in == nil || in.off.Load() {
		return nil, nil
	}
	p, _ := in.o.(Propagator)
	return in, p
}

// Propagates reports whether the observer carries traces, so that the headers of a call are read and written only then.
func Propagates() bool {
	_, p := propagator()
	return p != nil
}

// Incoming gives the traceparent of a server's call to a [Propagator], and returns the context for the call: ctx when nothing
// carries traces.
func Incoming(ctx context.Context, traceparent string) (out context.Context) {
	out = ctx
	in, p := propagator()
	if p == nil {
		return out
	}
	defer in.recovered()
	if next := p.Incoming(ctx, traceparent, ctx.Value(silentKey{}) != nil); next != nil {
		out = next
	}
	return out
}

// Outgoing returns the traceparent for a client's call with the context that Start returned, or "".
func Outgoing(ctx context.Context) (traceparent string) {
	in, p := propagator()
	if p == nil {
		return ""
	}
	defer in.recovered()
	return p.Outgoing(ctx)
}

// recovered is deferred around every call of the observer.
func (in *installed) recovered() {
	if recover() == nil || in.off.Swap(true) || in.broken == nil {
		return
	}
	// Nothing of the hook may reach the call, a panic of broken neither.
	defer func() { _ = recover() }()
	in.broken()
}
