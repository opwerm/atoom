package conformance_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"atoom.id/notify"
	"atoom.id/notify/conformance"
	"atoom.id/notify/conformance/plain"
)

const caller = "uid:1000"

func TestKit(t *testing.T) {
	d := &plain.Driver{}
	setup := conformance.MailSetup(caller)
	s, err := notify.New(notify.Options{
		Config: conformance.Config(setup), Driver: d, Build: "plain",
		Caller: func(context.Context) (string, bool) { return caller, true },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(s.Handler())
	defer stop()
	results := conformance.Run(context.Background(), c, conformance.Options{Setup: setup, Sink: d})
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results for %d cases", len(results), len(conformance.Cases()))
	}
	for _, r := range results {
		t.Run(r.Name, func(t *testing.T) {
			if r.Err != nil {
				t.Error(r.Err)
			}
			if r.Skipped != "" {
				t.Errorf("skipped: %s", r.Skipped)
			}
		})
	}
}
