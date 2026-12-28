package otel

import (
	"context"
	"log/slog"
)

// handler writes every record to stderr as it is, and gives a filtered copy to the bridge of the collector.
//
// The message of a record is sent as it is: at run time nothing tells a constant from a text that was put together. atoom's code
// logs constant messages only. A record without the place of its call is not sent: that is what package log writes through slog
// (a line of net/http about a client's address, say), whose message is put together from values.
type handler struct {
	stderr, send slog.Handler
}

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.stderr.Enabled(ctx, level)
}

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	err := h.stderr.Handle(ctx, r.Clone())
	if r.PC == 0 || !h.send.Enabled(ctx, r.Level) {
		return err
	}
	var kept []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		kept = filter(kept, a, 0)
		return true
	})
	c := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	c.AddAttrs(kept...)
	// The bridge does not fail: the collector's faults come through the error handler of the library (report.go).
	_ = h.send.Handle(ctx, c)
	return err
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var kept []slog.Attr
	for _, a := range attrs {
		kept = filter(kept, a, 0)
	}
	return handler{stderr: h.stderr.WithAttrs(attrs), send: h.send.WithAttrs(kept)}
}

// WithGroup names a group on stderr only: a group's name is not in the list of fields.
func (h handler) WithGroup(name string) slog.Handler {
	return handler{stderr: h.stderr.WithGroup(name), send: h.send}
}
