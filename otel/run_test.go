package otel

import (
	"context"
	"flag"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// listener stands for the flag --metrics of a main: it reads the page once when it is stopped.
type listener struct{ read string }

func (*listener) Wanted() bool { return true }

func (l *listener) Serve(page http.Handler) (func(), error) {
	return func() {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		l.read = w.Body.String()
	}, nil
}

func TestRun(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL})
	var stderr lines
	out, flags, before := log.Writer(), log.Flags(), slog.Default()
	log.SetOutput(&stderr)
	t.Cleanup(func() { log.SetOutput(out) })

	o := Options{Service: "atoom-test"}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	o.Register(fs)
	if err := fs.Parse([]string{"--otel-allow-plain-http"}); err != nil || !o.AllowPlainHTTP {
		t.Fatal("the flag", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	page := &listener{}
	status := Run(ctx, o, page, io.Discard, func(context.Context) int {
		slog.Default().Info("a line of the program", "bytes", 3)
		log.Print("a line of the package log")
		cancel() // as a signal does: what is left is still sent
		return 3
	})
	if status != 3 {
		t.Errorf("status %d, want the one of serve", status)
	}
	if got := stderr.String(); !strings.Contains(got, "INFO a line of the program bytes=3") || !strings.Contains(got, "a line of the package log") {
		t.Errorf("stderr is not as without telemetry: %q", got)
	}
	if got, want := c.paths(), []string{"/v1/logs", "/v1/metrics"}; !slices.Equal(got, want) {
		t.Errorf("paths %v, want %v", got, want)
	}
	if sent := string(c.all()); !strings.Contains(sent, "a line of the program") || strings.Contains(sent, "package log") {
		t.Error("the line of slog is not sent, or the line of the package log is")
	}
	if !strings.Contains(page.read, "target_info") {
		t.Errorf("the listener has no page: %q", page.read)
	}
	if slog.Default() != before || log.Flags() != flags {
		t.Error("the default logger is not put back")
	}

	// A wrong setting stops the program before it serves.
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "localhost:4318"})
	var said lines
	if status := Run(context.Background(), o, nil, &said, func(context.Context) int { t.Error("served"); return 0 }); status != 2 ||
		!strings.Contains(said.String(), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Errorf("status %d, %q", status, said.String())
	}
}
