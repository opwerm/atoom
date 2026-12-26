package main

import (
	"io"
	"slices"
	"testing"
	"time"

	"atoom.id/model"
)

var base = []string{"--socket", "/s", "--address", "http://127.0.0.1:1", "--model", "m", "--engine-version", "1", "--service", "l",
	"--reach", "machine"}

// Every flag reaches its setting.
func TestSettings(t *testing.T) {
	o, cfg, err := settings(append(slices.Clone(base), "--model-version", "q8", "--card", "bge-m3", "--server-batch", "2",
		"--texts", "3", "--text-bytes", "4", "--text-tokens", "5", "--call-bytes", "6", "--wall", "7s", "--concurrency", "8",
		"--question-concurrency", "9", "--check-every", "1m", "--token-file", "/t", "--price-currency", "EUR",
		"--price-input-micros", "10", "--price-output-micros", "11"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	l := o.Limits
	got := []uint64{uint64(o.ServerBatch), uint64(l.Texts), l.TextBytes, uint64(l.TextTokens), l.CallBytes, l.WallMs, //nolint:gosec // small numbers of the test
		uint64(l.Concurrency), uint64(l.QuestionConcurrency), o.Client.Price.InputPerMillionMicros, o.Client.Price.OutputPerMillionMicros}
	if !slices.Equal(got, []uint64{2, 3, 4, 5, 6, 7000, 8, 9, 10, 11}) {
		t.Errorf("%v", got)
	}
	if o.Card != "bge-m3" || o.CheckEvery != time.Minute || o.Client.ModelVersion != "q8" || o.Client.TokenFile != "/t" ||
		o.Client.Reach != model.ReachMachine || cfg.Socket != "/s" {
		t.Errorf("%+v %+v", o, cfg)
	}
}

// With no flag of a limit the limits are those of the port, and no tokens are counted.
func TestDefaults(t *testing.T) {
	o, _, err := settings(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	l := o.Limits
	if o.ServerBatch != 4 || l.Texts != 64 || l.TextBytes != 32<<10 || l.TextTokens != 0 || l.CallBytes != 1<<20 ||
		l.WallMs != 300_000 || l.Concurrency != 1 || l.QuestionConcurrency != 2 || o.CheckEvery != 10*time.Minute {
		t.Errorf("%+v %v", o, l)
	}
	for _, more := range [][]string{{"--server-batch", "0"}, {"--price-input-micros", "1"}, {"an-argument"}, {"--wall", "0"}} {
		if _, _, err := settings(append(slices.Clone(base), more...), io.Discard); err == nil {
			t.Errorf("%v: taken", more)
		}
	}
}
