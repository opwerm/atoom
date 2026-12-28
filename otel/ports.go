package otel

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"atoom.id/common/observe"
)

// Ports says which calls of the ports a program makes, and connects the hook of atoom.id/common/observe to the telemetry: each call
// is counted, and traced when traces are on. Set [Options.Ports] to use it.
type Ports struct {
	// Serves names what the program answers, and Calls what it calls: a service of atoom, such as
	// embedv1alpha1connect.EmbedServiceName, which stands for all its procedures, or one procedure, such as
	// "host.v1.EmbedService/Embed" (a leading slash is taken off). Their counters start at 0. rpc.method is a procedure of atoom or one
	// named here, else "other"; a host names at most 256 procedures that are not atoom's.
	Serves, Calls []string
	// TrustTraceparent lets a server take the traceparent of a caller, so that its spans are children of the caller's. Without it each
	// call that arrives starts a new trace. Set it only where the listener admits callers that the program trusts. A driver in the
	// process of its host is trusted in any case.
	TrustTraceparent bool
}

// maxHostProcedures is how many procedures that are not atoom's a host may name.
const maxHostProcedures = 256

const (
	otherProcedure = "other"
	rpcSystem      = "connectrpc"

	attrMethod  = attribute.Key("rpc.method")
	attrSystem  = attribute.Key("rpc.system.name")
	attrOutcome = attribute.Key("atoom.outcome")
	attrSide    = attribute.Key("atoom.side")
	attrError   = attribute.Key(errorTypeKey)
	attrLE      = attribute.Key("le")

	outcomeRefused = "refused"
)

// faults are the codes of the errors counter that start at 0 for each procedure named: those that say the service failed.
var faults = []string{"deadline_exceeded", "internal", "resource_exhausted", "unavailable", "unknown"}

// resolved is a checked Ports: the procedures named, without their leading slash, and every word that rpc.method may be.
type resolved struct {
	serves, calls []string
	known         map[string]bool
	trust         bool
}

func (p *Ports) resolve() (resolved, error) {
	r := resolved{known: atoomProcedures(), trust: p.TrustTraceparent}
	host := map[string]bool{}
	expand := func(names []string) ([]string, error) {
		var out []string
		for _, name := range names {
			name = strings.TrimPrefix(name, "/")
			if !strings.Contains(name, "/") {
				methods, ok := services[name]
				if !ok {
					return nil, fmt.Errorf("otel: Ports names a service that is not atoom's: name its procedures (%q)", name)
				}
				for _, m := range strings.Fields(methods) {
					out = append(out, name+"/"+m)
				}
				continue
			}
			if !r.known[name] {
				host[name] = true
			}
			out = append(out, name)
		}
		return out, nil
	}
	var err error
	if r.serves, err = expand(p.Serves); err != nil {
		return resolved{}, err
	}
	if r.calls, err = expand(p.Calls); err != nil {
		return resolved{}, err
	}
	if len(host) > maxHostProcedures {
		return resolved{}, errors.New("otel: Ports names more than 256 procedures that are not atoom's")
	}
	for name := range host {
		r.known[name] = true
	}
	return r, nil
}

// observer is the adapter from observe.Observer to the providers.
type observer struct {
	known map[string]bool

	// The duration histograms, by side and by the ladder of buckets. Each ladder is a meter of its own: the boundaries belong to the
	// instrument, and one program may call a store and a model.
	duration [2][2]metric.Float64Histogram
	active   metric.Int64UpDownCounter
	failed   metric.Int64Counter
	// For the ports that use keys: a counter for each bucket and one for the calls, and no sum, which would give the exact time of one
	// signature to whoever reads twice.
	keyBuckets, keyCount metric.Int64Counter
	release              metric.Int64Counter

	tracer trace.Tracer // nil when traces are off
}

func newObserver(r resolved, meters metric.MeterProvider, tracers trace.TracerProvider, traces bool) (*observer, error) {
	o := &observer{known: r.known}
	var errs []error
	keep := func(err error) { errs = append(errs, err) }
	call := metric.WithUnit("{call}")
	m := meters.Meter(scope + "/rpc")
	for class, ladder := range [][]float64{classFast: FastBuckets(), classModel: ModelBuckets()} {
		meter := m
		if portClass(class) == classModel {
			meter = meters.Meter(scope + "/rpc/model")
		}
		for side, name := range []string{observe.Server: "rpc.server.call.duration", observe.Client: "rpc.client.call.duration"} {
			h, err := meter.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription("Duration of the calls of a port."),
				metric.WithExplicitBucketBoundaries(ladder...))
			keep(err)
			o.duration[side][class] = h
		}
	}
	var err error
	o.active, err = m.Int64UpDownCounter("atoom.rpc.active", call, metric.WithDescription("Calls of a port that run now."))
	keep(err)
	o.failed, err = m.Int64Counter("atoom.rpc.errors", call, metric.WithDescription("Calls of a port that failed."))
	keep(err)
	o.keyBuckets, err = m.Int64Counter("atoom.rpc.duration.buckets", call,
		metric.WithDescription("Calls of a port that uses keys that took at most le seconds."))
	keep(err)
	o.keyCount, err = m.Int64Counter("atoom.rpc.duration.count", call, metric.WithDescription("Calls of a port that uses keys."))
	keep(err)
	o.release, err = m.Int64Counter("atoom.pinrelease.calls", call, metric.WithDescription("Calls of the PIN release by outcome."))
	keep(err)
	if err := errors.Join(errs...); err != nil {
		return nil, errors.New("otel: the instruments of the calls cannot be made")
	}
	if traces {
		o.tracer = tracers.Tracer(scope + "/rpc")
	}
	o.zero(observe.Server, r.serves)
	o.zero(observe.Client, r.calls)
	return o, nil
}

// zero starts the counters of the named procedures, so that the first error after a start is seen as an increase. A histogram of
// the library cannot start at 0.
func (o *observer) zero(side observe.Side, procedures []string) {
	ctx := context.Background()
	results := []observe.Result{observe.OK, observe.Conflict, observe.NotFound, observe.Failed}
	for _, p := range procedures {
		method, sideAttr := attrMethod.String(p), attrSide.String(side.String())
		class := classOf(p)
		if class == classPINRelease {
			for _, outcome := range []string{observe.OK.String(), outcomeRefused} {
				o.release.Add(ctx, 0, metric.WithAttributes(attrOutcome.String(outcome)))
			}
			continue
		}
		o.active.Add(ctx, 0, metric.WithAttributes(method, sideAttr))
		for _, code := range faults {
			o.failed.Add(ctx, 0, metric.WithAttributes(method, sideAttr, attrError.String(code)))
		}
		if class == classKey {
			for _, result := range results {
				o.countKey(ctx, side, p, result, -1)
			}
		}
	}
}

// countKey adds one call of a key port that took d to the counters of its buckets; a negative d adds 0 to each, to start them.
func (o *observer) countKey(ctx context.Context, side observe.Side, method string, result observe.Result, d time.Duration) {
	attrs := []attribute.KeyValue{
		attrMethod.String(method), attrSystem.String(rpcSystem), attrOutcome.String(result.String()), attrSide.String(side.String()),
	}
	add := int64(1)
	if d < 0 {
		add = 0
	}
	for _, le := range append(FastBuckets(), math.Inf(1)) {
		n := add
		if d.Seconds() > le {
			n = 0
		}
		word := "+Inf"
		if !math.IsInf(le, 1) {
			word = strconv.FormatFloat(le, 'g', -1, 64)
		}
		o.keyBuckets.Add(ctx, n, metric.WithAttributes(append(slices.Clip(attrs), attrLE.String(word))...))
	}
	o.keyCount.Add(ctx, add, metric.WithAttributes(attrs...))
}

// sendKey is the context key of the span whose traceparent a client's call sends.
type sendKey struct{}

// Start implements observe.Observer. Nothing of a call but its procedure, its side and its outcome is recorded.
func (o *observer) Start(ctx context.Context, op observe.Op) (context.Context, func(observe.Outcome)) {
	method := op.Procedure
	if !o.known[method] {
		method = otherProcedure
	}
	class := classOf(op.Procedure)
	if o.tracer != nil {
		// A call under a traced call must not send that one's traceparent as its own.
		ctx = context.WithValue(ctx, sendKey{}, nil)
	}
	if class == classPINRelease {
		return ctx, func(out observe.Outcome) {
			word := observe.OK.String()
			if out.Code != "" {
				word = outcomeRefused
			}
			o.release.Add(context.Background(), 1, metric.WithAttributes(attrOutcome.String(word)))
		}
	}
	methodAttr, sideAttr := attrMethod.String(method), attrSide.String(op.Side.String())
	running := metric.WithAttributes(methodAttr, sideAttr)
	o.active.Add(ctx, 1, running)
	var span trace.Span
	if o.tracer != nil && class != classKey {
		kind := trace.SpanKindServer
		if op.Side == observe.Client {
			kind = trace.SpanKindClient
		}
		ctx, span = o.tracer.Start(ctx, method, trace.WithSpanKind(kind),
			trace.WithAttributes(methodAttr, attrSystem.String(rpcSystem)))
		ctx = context.WithValue(ctx, sendKey{}, span)
	}
	began := time.Now()
	return ctx, func(out observe.Outcome) {
		took := time.Since(began)
		// The context of the call may be canceled: the numbers are recorded all the same.
		ctx := context.WithoutCancel(ctx)
		o.active.Add(ctx, -1, running)
		errorType := out.Reason
		if errorType == "" {
			errorType = out.Code
		}
		if out.Code != "" {
			o.failed.Add(ctx, 1, metric.WithAttributes(methodAttr, sideAttr, attrError.String(errorType)))
		}
		if class == classKey {
			o.countKey(ctx, op.Side, method, out.Result, took)
		} else {
			o.duration[op.Side][class].Record(ctx, took.Seconds(),
				metric.WithAttributes(methodAttr, attrSystem.String(rpcSystem), attrOutcome.String(out.Result.String())))
		}
		if span == nil {
			return
		}
		span.SetAttributes(attrOutcome.String(out.Result.String()))
		if out.Code != "" {
			// The code word and never the text of an error.
			span.SetStatus(codes.Error, out.Code)
			span.SetAttributes(attrError.String(errorType))
		}
		span.End()
	}
}

// tracing is the observer of a program with traces on: it carries traceparent, and never tracestate or baggage.
type tracing struct {
	*observer
	trust bool
}

const traceparent = "traceparent"

// Incoming implements observe.Propagator: the caller's traceparent is taken only from a caller that the program trusts.
func (t tracing) Incoming(ctx context.Context, value string, inProcess bool) context.Context {
	if !t.trust && !inProcess {
		return ctx
	}
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{traceparent: value})
}

// Outgoing implements observe.Propagator: only a span that is recorded is sent on.
func (t tracing) Outgoing(ctx context.Context) string {
	span, _ := ctx.Value(sendKey{}).(trace.Span)
	if span == nil || !span.IsRecording() {
		return ""
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(trace.ContextWithSpan(ctx, span), carrier)
	return carrier[traceparent]
}
