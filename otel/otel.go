package otel

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/go-logr/logr"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	otelapi "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"atoom.id/common/observe"
)

// shutdownLimit is the time Shutdown takes at most when its context names no limit of its own.
const shutdownLimit = 5 * time.Second

// scope is the name of the instrumentation scope of the log records.
const scope = "atoom.id/otel"

// Options are what a main says about itself. The addresses and switches are the standard variables of OpenTelemetry (the README
// lists them).
type Options struct {
	// Service is service.name, such as "atoom-embed-openai"; required. OTEL_SERVICE_NAME replaces it.
	Service string
	// Version is service.version; "" sends none.
	Version string
	// Stderr writes every log line, unchanged; nil is JSON to os.Stderr. Its level is the level of what is sent too.
	Stderr slog.Handler
	// Getenv reads the variables that this package judges: the switches, addresses, protocols, time limits and certificate files.
	// Nil is os.Getenv. The libraries read their other variables, such as headers and intervals, from the environment themselves.
	Getenv func(string) string
	// AllowPlainHTTP lets an address with http name a host that is not loopback, as a collector of a cluster does. What is sent,
	// and the headers, are then in clear on the network.
	AllowPlainHTTP bool
	// Prometheus collects the metrics for reading too, with or without an address: [Telemetry.MetricsHandler] serves them.
	Prometheus bool
	// Ports, when not nil, connects the hook of the ports (atoom.id/common/observe), process-wide: their calls are counted, and traced
	// when traces are on. It is an option of Start and not a call of its own, so that the list is checked with the settings and
	// Shutdown takes the hook out. It is connected only when something is collected. A host that has an observer of its own leaves it
	// nil.
	Ports *Ports
}

// Telemetry is what Start connected.
type Telemetry struct {
	logger  *slog.Logger
	meter   metric.MeterProvider
	tracer  trace.TracerProvider
	handler http.Handler

	report    *reporter
	sendsLogs bool
	unhook    func() // takes the observer of the ports out
	stops     []func(context.Context) error
	once      sync.Once
}

// Logger writes to stderr, and to the collector where an address is set.
func (t *Telemetry) Logger() *slog.Logger { return t.logger }

// MeterProvider makes the meters of the program. It records nothing when the metrics are neither sent nor read.
func (t *Telemetry) MeterProvider() metric.MeterProvider { return t.meter }

// TracerProvider makes the tracers of the program. It records nothing unless traces are switched on.
func (t *Telemetry) TracerProvider() trace.TracerProvider { return t.tracer }

// MetricsHandler answers with the metrics in the text of Prometheus, from a registry of its own. It is nil without
// Options.Prometheus. The main decides where it listens.
func (t *Telemetry) MetricsHandler() http.Handler { return t.handler }

// Start reads the settings and connects the libraries. It opens no connection. An error says that a setting is wrong; it names the
// variable and never its value. Start is called once: it sets the providers, the error handler and the logger of the libraries for
// the whole process.
func Start(ctx context.Context, o Options) (*Telemetry, error) {
	if o.Service == "" {
		return nil, errors.New("otel: Options.Service is required")
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Stderr == nil {
		o.Stderr = slog.NewJSONHandler(os.Stderr, nil)
	}
	s, err := readSettings(o.Getenv, o.AllowPlainHTTP)
	if err != nil {
		return nil, err
	}
	var ports resolved
	if o.Ports != nil {
		if ports, err = o.Ports.resolve(); err != nil {
			return nil, err
		}
	}
	t := &Telemetry{
		logger: slog.New(o.Stderr),
		meter:  metricnoop.NewMeterProvider(),
		tracer: tracenoop.NewTracerProvider(),
		report: newReporter(o.Stderr),
	}
	var registry *promclient.Registry
	if o.Prometheus {
		registry = promclient.NewRegistry()
		t.handler = promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	}
	if s.disabled || !s.logs.sends() && !s.metrics.sends() && !s.traces.sends() && !o.Prometheus {
		return t, nil
	}
	// Before the first exporter: a variable that a library cannot read goes through these.
	otelapi.SetErrorHandler(t.report)
	otelapi.SetLogger(logr.New(sink{t.report}))

	// The attributes of the resource: the name and version of the program, the library, and what the operator adds with
	// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES. No host name and no process.
	own := []attribute.KeyValue{attribute.String("service.name", o.Service)}
	if o.Version != "" {
		own = append(own, attribute.String("service.version", o.Version))
	}
	res, err := resource.New(ctx, resource.WithAttributes(own...), resource.WithTelemetrySDK(), resource.WithFromEnv())
	if err != nil {
		return nil, errors.New("otel: OTEL_RESOURCE_ATTRIBUTES cannot be read")
	}
	if err := t.connect(ctx, o, s, res, registry); err != nil {
		t.Shutdown(ctx)
		return nil, err
	}
	if o.Ports != nil && (s.metrics.sends() || registry != nil || s.traces.sends()) {
		if err := t.observe(ports, s.traces.sends()); err != nil {
			t.Shutdown(ctx)
			return nil, err
		}
	}
	return t, nil
}

// observe connects the adapter to the hook of the ports.
func (t *Telemetry) observe(ports resolved, traces bool) error {
	o, err := newObserver(ports, t.meter, t.tracer, traces)
	if err != nil {
		return err
	}
	var hook observe.Observer = o
	if traces {
		hook = tracing{observer: o, trust: ports.trust}
	}
	t.unhook = observe.Set(hook, func() { t.logger.Error("telemetry: the observer of the ports panicked and is switched off") })
	return nil
}

// connect builds what the settings ask for, and nothing else.
func (t *Telemetry) connect(ctx context.Context, o Options, s settings, res *resource.Resource, registry *promclient.Registry) error {
	// The errors of the constructors can quote a setting: they are not passed on.
	if s.logs.sends() {
		client, err := newClient(s.logs, o.AllowPlainHTTP)
		if err != nil {
			return err
		}
		exporter, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(s.logs.endpoint.String()), otlploghttp.WithHTTPClient(client))
		if err != nil {
			return errors.New("otel: the exporter of logs cannot be made")
		}
		p := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)))
		t.stops = append(t.stops, p.Shutdown)
		t.logger = slog.New(handler{stderr: o.Stderr, send: otelslog.NewHandler(scope, otelslog.WithLoggerProvider(p))})
		t.sendsLogs = true
	}
	if s.metrics.sends() || registry != nil {
		// No exemplars, whatever OTEL_METRICS_EXEMPLAR_FILTER says: one is the exact value of one call, with its time and the id of its
		// trace.
		opts := []sdkmetric.Option{sdkmetric.WithResource(res), sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter)}
		if registry != nil {
			reader, err := prometheus.New(prometheus.WithRegisterer(registry), prometheus.WithoutScopeInfo(),
				prometheus.WithAggregationSelector(aggregation))
			if err != nil {
				return errors.New("otel: the reader for Prometheus cannot be made")
			}
			opts = append(opts, sdkmetric.WithReader(reader))
		}
		if s.metrics.sends() {
			client, err := newClient(s.metrics, o.AllowPlainHTTP)
			if err != nil {
				return err
			}
			exporter, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(s.metrics.endpoint.String()),
				otlpmetrichttp.WithHTTPClient(client), otlpmetrichttp.WithAggregationSelector(aggregation))
			if err != nil {
				return errors.New("otel: the exporter of metrics cannot be made")
			}
			opts = append(opts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)))
		}
		p := sdkmetric.NewMeterProvider(opts...)
		t.stops = append(t.stops, p.Shutdown)
		t.meter = p
		otelapi.SetMeterProvider(p)
	}
	if s.traces.sends() {
		client, err := newClient(s.traces, o.AllowPlainHTTP)
		if err != nil {
			return err
		}
		exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(s.traces.endpoint.String()), otlptracehttp.WithHTTPClient(client))
		if err != nil {
			return errors.New("otel: the exporter of traces cannot be made")
		}
		p := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithBatcher(exporter))
		t.stops = append(t.stops, p.Shutdown)
		t.tracer = p
		otelapi.SetTracerProvider(p)
	}
	return nil
}

// Shutdown takes the observer of the ports out, sends what is left and stops: call it after the last call. It takes the time of ctx at most: a collector that is away, refuses or never answers makes
// nothing fail and nothing wait longer. A ctx without a deadline gets one of 5 seconds. A ctx that is already canceled, as the
// context of a signal is when the program stops, is taken as one without a deadline. A second call does nothing.
func (t *Telemetry) Shutdown(ctx context.Context) {
	t.once.Do(func() {
		if t.unhook != nil {
			t.unhook()
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			ctx = context.WithoutCancel(ctx)
		}
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, shutdownLimit)
			defer cancel()
		}
		var wg sync.WaitGroup
		for _, stop := range t.stops {
			// At the same time, so that one signal cannot take the time of another.
			wg.Go(func() {
				if err := stop(ctx); err != nil {
					t.report.Handle(err)
				}
			})
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
		}
	})
}
