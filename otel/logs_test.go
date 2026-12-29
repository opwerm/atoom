package otel

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// canary is a text that must never leave: in no place of a record may it reach the collector.
const canary = "CANARY-made-up-private-text"

type valuer struct{}

func (valuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("reason", canary), slog.String(canary, "x"), slog.Int("bytes", 1))
}

type shown struct{ Secret string }

func (s shown) String() string { return s.Secret }

func TestNothingOfACanaryIsSent(t *testing.T) {
	c, s := collect(t)
	clean(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": s.URL, "OTEL_METRICS_EXPORTER": "none"})
	stderr := &lines{}
	tel := start(t, Options{Stderr: stderr.handler()})
	l := tel.Logger()

	wrapped := fmt.Errorf("%s: %w", canary, errors.New(canary))
	bare := []any{canary}
	l.Info("canary test line", bare...)    // an argument with no key
	l.Info("canary test line", canary, 1)  // a field's name
	l.Info("canary test line", canary, "") // and with a string
	for _, key := range []string{"reason", "code", "outcome", "procedure", "version", "wait", "since", "bytes", "ms", "unknown", "err", "error", "cause", "error.type"} {
		l.Info("canary test line", key, canary)
	}
	l.Info("canary test line", "err", wrapped)
	l.Info("canary test line", canary, wrapped)
	l.Info("canary test line", "reason", wrapped)
	l.Info("canary test line", "err", connect.NewError(connect.CodeNotFound, errors.New(canary)))
	l.Info("canary test line", "reason", shown{canary}, "outcome", []string{canary})
	l.Info("canary test line", slog.Any("bytes", struct{ A string }{canary}))
	l.Info("canary test line", slog.Group(canary, slog.String("reason", canary), slog.Int("bytes", 2), slog.String(canary, "y")))
	l.Info("canary test line", "value", valuer{})
	l.With(canary, canary, "reason", canary).Info("canary test line")
	l.WithGroup(canary).With("x", canary).Info("canary test line", "reason", canary)
	l.ErrorContext(context.Background(), "canary test line", "err", wrapped, "cause", canary)

	// What package log writes through slog, as net/http does, has a message that is put together from values.
	old, flags, prefix := slog.Default(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(os.Stderr)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
	slog.SetDefault(l)
	log.Printf("handshake error from %s", canary)

	tel.Shutdown(context.Background())
	sent := c.all()
	if strings.Contains(string(sent), canary) {
		t.Errorf("the canary was sent")
	}
	for _, r := range c.requests() {
		for _, v := range r.header {
			if strings.Contains(strings.Join(v, " "), canary) {
				t.Errorf("the canary was sent in a header")
			}
		}
	}
	// The lines arrived, with what may go: the errors as one word each.
	for _, want := range []string{"canary test line", "error.type", "not_found", "other"} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("%q was not sent", want)
		}
	}
	// stderr has everything, as before.
	for _, want := range []string{canary, "handshake error from", `"reason":"` + canary + `"`} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q", want)
		}
	}
}

func attrs(as []slog.Attr) string {
	var out []string
	for _, a := range as {
		out = append(out, a.Key+"="+a.Value.String())
	}
	return strings.Join(out, " ")
}

func TestFilter(t *testing.T) {
	coded := connect.NewError(connect.CodeUnavailable, errors.New("x"))
	for name, c := range map[string]struct {
		in   []slog.Attr
		want string
	}{
		"numbers": {[]slog.Attr{slog.Int("bytes", 3), slog.Duration("took", time.Second), slog.Bool("sent", true)}, "bytes=3 took=1s sent=true"},
		"words": {[]slog.Attr{slog.String("reason", "busy"), slog.String("outcome", "ok"), slog.String("code", "Busy")},
			"reason=busy outcome=ok"},
		"shapes": {[]slog.Attr{
			slog.String("procedure", "atoom.store.v1alpha1.ItemService/Get"), slog.String("version", "v0.37.1-0.20261229000000-0123456789ab"),
			slog.String("wait", "1.5s"), slog.String("since", "2026-12-29T10:00:00Z"),
		}, "procedure=atoom.store.v1alpha1.ItemService/Get version=v0.37.1-0.20261229000000-0123456789ab wait=1.5s since=2026-12-29T10:00:00Z"},
		"a failed call": {[]slog.Attr{slog.String("call", "PutObject"), slog.String("method", "Transact"), slog.String("kind", "NotFound")},
			"call=PutObject method=Transact kind=NotFound"},
		"a code of PostgreSQL": {[]slog.Attr{slog.String("sqlstate", "40P01"), slog.String("code", "SQLSTATE 23505")}, "sqlstate=40P01 code=SQLSTATE 23505"},
		"a code of SQLite":     {[]slog.Attr{slog.String("code", "SQLITE 5")}, "code=SQLITE 5"},
		"not a code": {[]slog.Attr{
			slog.String("code", "*errors.errorString"), slog.String("sqlstate", "a text"), slog.String("call", "23505"),
		}, ""},
		"not of the shape": {[]slog.Attr{
			slog.String("procedure", "a.b/C"), slog.String("version", "1.2.3-some-words"), slog.String("wait", "soon"), slog.String("bytes", "3"),
		}, ""},
		"an unknown name":   {[]slog.Attr{slog.Int("serial", 7), slog.String("caller", "busy")}, ""},
		"an error":          {[]slog.Attr{slog.Any("err", coded)}, "error.type=unavailable"},
		"a wrapped error":   {[]slog.Attr{slog.Any("anything", fmt.Errorf("a: %w", coded))}, "error.type=unavailable"},
		"a canceled call":   {[]slog.Attr{slog.Any("err", fmt.Errorf("a: %w", context.Canceled))}, "error.type=canceled"},
		"a deadline":        {[]slog.Attr{slog.Any("err", context.DeadlineExceeded)}, "error.type=deadline_exceeded"},
		"another error":     {[]slog.Attr{slog.Any("err", io.EOF)}, "error.type=other"},
		"the text of one":   {[]slog.Attr{slog.String("error", "a text")}, "error.type=other"},
		"an empty text":     {[]slog.Attr{slog.String("error", "")}, ""},
		"two errors":        {[]slog.Attr{slog.Any("err", coded), slog.Any("cause", io.EOF)}, "error.type=unavailable"},
		"a group":           {[]slog.Attr{slog.Group("g", slog.Group("h", slog.Int("bytes", 1)), slog.String("name", "x"))}, "bytes=1"},
		"a name once":       {[]slog.Attr{slog.Int("bytes", 1), slog.Group("g", slog.Int("bytes", 2))}, "bytes=1"},
		"a number as error": {[]slog.Attr{slog.Int("err", 4)}, ""},
	} {
		var got []slog.Attr
		for _, a := range c.in {
			got = filter(got, a, 0)
		}
		if attrs(got) != c.want {
			t.Errorf("%s: %q, want %q", name, attrs(got), c.want)
		}
	}
}

var update = flag.Bool("update", false, "write testdata/fields.txt")

// The list of what may be sent is testdata/fields.txt: a change of it is a change that a review sees.
func TestTheListOfFieldsIsTheOneOfTestdata(t *testing.T) {
	var b strings.Builder
	b.WriteString("# The fields a log line may carry to the collector, and what each may be (fields.go). go test -update writes this file.\n")
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&b, "field %s %s\n", name, fields[name])
	}
	sorted := slices.Clone(words)
	slices.Sort(sorted)
	for _, w := range sorted {
		fmt.Fprintf(&b, "word %s\n", w)
	}
	if *update {
		if err := os.WriteFile("testdata/fields.txt", []byte(b.String()), 0o644); err != nil { //nolint:gosec // a file of the repository
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/fields.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != b.String() {
		t.Errorf("testdata/fields.txt is not the list of fields.go:\n%s", b.String())
	}
}
