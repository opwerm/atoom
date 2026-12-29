package otel

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
)

// MetricsListener is where a main lets its metrics be read. atoom.id/socket has one: Metrics, the flag --metrics.
type MetricsListener interface {
	// Wanted says whether the program was asked for it.
	Wanted() bool
	// Serve listens and answers with page until stop is called.
	Serve(page http.Handler) (stop func(), err error)
}

// Register adds the flag --otel-allow-plain-http to fs, for Options.AllowPlainHTTP.
func (o *Options) Register(fs *flag.FlagSet) {
	fs.BoolVar(&o.AllowPlainHTTP, "otel-allow-plain-http", o.AllowPlainHTTP,
		"send telemetry over http without TLS to a collector that is not loopback")
}

// Run is all a main does about telemetry: it calls [Start], runs serve, and calls [Telemetry.Shutdown] after it, so serve returns
// when the last call has been answered. It returns the exit status of serve, 2 when a setting is wrong, and 1 when the metrics cannot
// be listened for; serve does not run then.
//
// Unless o says otherwise, the log stays on stderr in the form of the default logger. Where logs are sent, the default logger of
// log/slog is the logger of the telemetry while serve runs, so whatever takes its logger inside serve is sent too; what is written
// with the package log is not. metrics, when not nil and wanted, serves the metrics while serve runs.
func Run(ctx context.Context, o Options, metrics MetricsListener, stderr io.Writer, serve func(context.Context) int) int {
	before := slog.Default()
	if o.Stderr == nil {
		o.Stderr = before.Handler()
	}
	o.Prometheus = o.Prometheus || metrics != nil && metrics.Wanted()
	t, err := Start(ctx, o)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	if t.sendsLogs {
		// The handler of the default logger may write through the package log, which SetDefault turns back to the new logger: the
		// output of log is put back, or one line would go round for ever.
		out, flags := log.Writer(), log.Flags()
		slog.SetDefault(t.Logger())
		log.SetOutput(out)
		log.SetFlags(flags)
		defer slog.SetDefault(before)
	}
	defer t.Shutdown(ctx)
	if metrics != nil && metrics.Wanted() {
		stop, err := metrics.Serve(t.MetricsHandler())
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		defer stop()
	}
	return serve(ctx)
}
