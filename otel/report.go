package otel

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// reportEvery is how often at most a fault of the libraries gets a line.
const reportEvery = time.Minute

// reporter writes the faults of the OpenTelemetry libraries to stderr, never to the collector. A line holds the kind of the fault
// and nothing of its text: the text holds addresses, answers of a collector and values of variables.
type reporter struct {
	log *slog.Logger
	now func() time.Time

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func newReporter(stderr slog.Handler) *reporter {
	return &reporter{log: slog.New(stderr), now: time.Now}
}

func (r *reporter) report(kind string) {
	r.mu.Lock()
	now := r.now()
	if !r.last.IsZero() && now.Sub(r.last) < reportEvery {
		r.suppressed++
		r.mu.Unlock()
		return
	}
	n := r.suppressed
	r.last, r.suppressed = now, 0
	r.mu.Unlock()
	r.log.LogAttrs(context.Background(), slog.LevelWarn, "telemetry: the OpenTelemetry library reported a fault",
		slog.String(errorTypeKey, kind), slog.Int("suppressed", n))
}

// Handle is the error handler of the libraries.
func (r *reporter) Handle(err error) { r.report(faultKind(err)) }

// faultKind is timeout, canceled, certificate, connection or other.
func faultKind(err error) string {
	var (
		cert *tls.CertificateVerificationError
		ne   net.Error
		op   *net.OpError
		ue   *url.Error
	)
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &cert):
		return "certificate"
	case errors.As(err, &op) || errors.As(err, &ue):
		return "connection"
	}
	return "other"
}

// The libraries also write through a logger of their own, which by default goes to stderr with values. sink takes its place: an
// error is reported like any other, a warning about dropped data as "dropped", and the rest is left out.
type sink struct{ r *reporter }

func (s sink) Init(logr.RuntimeInfo)          {}
func (s sink) Enabled(level int) bool         { return level <= 1 } // the library's warnings are level 1
func (s sink) WithName(string) logr.LogSink   { return s }
func (s sink) WithValues(...any) logr.LogSink { return s }

func (s sink) Info(_ int, msg string, _ ...any) {
	if strings.Contains(msg, "dropped") {
		s.r.report("dropped")
	}
}

func (s sink) Error(err error, _ string, _ ...any) { s.r.Handle(err) }
