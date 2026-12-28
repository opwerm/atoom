// Package otel connects the official OpenTelemetry libraries to a program: a main calls [Start] once, at its start. Nothing leaves
// the machine unless an address is set.
//
//	t, err := otel.Start(ctx, otel.Options{Service: "atoom-embed-openai", Version: v, Stderr: handler})
//	if err != nil { /* a setting is wrong: do not start */ }
//	slog.SetDefault(t.Logger()) // stderr always, and the collector where an address is set
//	defer t.Shutdown(ctx)
//
// It is for a main, and for a host that wants the same. No library of atoom imports it, or any module of OpenTelemetry.
//
// What leaves the machine is decided in four places: the settings (settings.go) say whether anything is sent at all; the HTTP
// client (client.go) says to whom; the list of allowed fields (fields.go) says what a log line carries; and the errors of the
// libraries stay here (report.go).
package otel

// The adapter to the hook of the ports (atoom.id/common/observe) goes into this package: it takes the providers of a [Telemetry].
