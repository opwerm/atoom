package main

import (
	"io"
	"slices"
	"testing"
	"time"

	"atoom.id/common/nodump"
	"atoom.id/model"
)

var base = []string{"--socket", "/s", "--address", "http://127.0.0.1:1", "--model", "m", "--engine-version", "1", "--service", "l",
	"--reach", "machine"}

// Every flag of the driver reaches its setting; the flags of the guard are the socket's own.
func TestSettings(t *testing.T) {
	var accepts nodump.Options
	var ahead bool
	o, cfg, err := settings([]string{"--socket", "/s", "--address", "http://10.0.0.1:1", "--allow-plain-http", "--model", "m",
		"--model-version", "q8", "--engine-name", "llama.cpp", "--engine-version", "1", "--service", "l", "--reach", "hosted",
		"--region", "eu-1", "--region", "eu-2", "--server-batch", "2", "--candidates", "3", "--question-bytes", "4",
		"--pair-bytes", "5", "--call-bytes", "6", "--wall", "7s", "--concurrency", "8", "--check-every", "1m", "--check-ahead",
		"--token-file", "/t", "--price-currency", "EUR", "--price-input-micros", "10", "--price-output-micros", "11"},
		&accepts, new(telemetry), &ahead, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	c, l := o.Client, o.Limits
	words := []string{c.Address, c.Model, c.ModelVersion, c.EngineName, c.EngineVersion, c.Service, c.TokenFile, c.Price.Currency,
		cfg.Socket}
	if !slices.Equal(words, []string{"http://10.0.0.1:1", "m", "q8", "llama.cpp", "1", "l", "/t", "EUR", "/s"}) {
		t.Errorf("%q", words)
	}
	got := []uint64{uint64(o.ServerBatch), uint64(l.Candidates), l.QuestionBytes, l.PairBytes, l.CallBytes, l.WallMs, //nolint:gosec // small numbers of the test
		uint64(l.Concurrency), uint64(l.PairTokens), c.Price.InputPerMillionMicros, c.Price.OutputPerMillionMicros}
	if !slices.Equal(got, []uint64{2, 3, 4, 5, 6, 7000, 8, 0, 10, 11}) {
		t.Errorf("%v", got)
	}
	if !c.AllowPlainHTTP || c.Reach != model.ReachHosted || !slices.Equal(c.Regions, []string{"eu-1", "eu-2"}) ||
		o.CheckEvery != time.Minute || !ahead {
		t.Errorf("%+v", o)
	}
}

func TestReach(t *testing.T) {
	for word, want := range map[string]model.Reach{
		"machine": model.ReachMachine, "network": model.ReachNetwork, "hosted": model.ReachHosted, "moon": 0,
	} {
		// The last word of a flag said twice holds.
		o, _, err := settings(append(slices.Clone(base), "--reach", word), new(nodump.Options), new(telemetry), new(bool), io.Discard)
		if err != nil || o.Client.Reach != want {
			t.Errorf("%q: %v %v", word, o.Client.Reach, err)
		}
	}
}

// With no flag but the required ones the limits are those of the port, and nothing of safety is off.
func TestDefaults(t *testing.T) {
	var ahead bool
	o, _, err := settings(base, new(nodump.Options), new(telemetry), &ahead, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	l, c := o.Limits, o.Client
	if o.ServerBatch != 4 || l.Candidates != 50 || l.QuestionBytes != 8<<10 || l.PairBytes != 32<<10 || l.PairTokens != 0 ||
		l.CallBytes != 1<<20 || l.WallMs != 300_000 || l.Concurrency != 2 || o.CheckEvery != 10*time.Minute {
		t.Errorf("%+v %v", o, l)
	}
	if c.AllowPlainHTTP || c.EngineName != "openai-compatible" || c.Price != nil || c.TokenFile != "" || c.Regions != nil || ahead {
		t.Errorf("%+v", c)
	}
}

func TestBadSettings(t *testing.T) {
	// One over what 32 bits hold would come out as 1.
	const over = "4294967297"
	for _, more := range [][]string{
		{"--server-batch", "0"}, {"--server-batch", "1025"}, {"--candidates", over}, {"--concurrency", over},
		{"--price-input-micros", "1"}, {"--price-output-micros", "1"}, {"an-argument"}, {"--wall", "-1s"},
	} {
		if _, _, err := settings(append(slices.Clone(base), more...), new(nodump.Options), new(telemetry), new(bool), io.Discard); err == nil {
			t.Errorf("%v: taken", more)
		}
	}
}
