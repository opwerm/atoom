package main

import (
	"io"
	"testing"
	"time"

	atoomsocket "atoom.id/socket"
)

func TestTheLimitsOfTheListener(t *testing.T) {
	required := []string{
		"--root", "/r", "--listen", ":1", "--tls-cert", "/c", "--tls-key", "/k",
		"--spiffe-trust-domain", "home.example", "--spiffe-bundle", "/b",
	}
	with := func(more ...string) (flags, error) {
		return settings(append(append([]string{}, required...), more...), &telemetry{}, io.Discard)
	}
	for _, c := range []struct {
		args    []string
		places  int
		timeout time.Duration
	}{
		{nil, atoomsocket.DefaultMaxUnaccepted, atoomsocket.DefaultAcceptTimeout},
		{[]string{"--max-unaccepted", "512", "--accept-timeout", "3s"}, 512, 3 * time.Second},
	} {
		f, err := with(c.args...)
		if err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if cfg := f.listener(); cfg.MaxUnaccepted != c.places || cfg.AcceptTimeout != c.timeout {
			t.Errorf("%v: %d places for %v", c.args, cfg.MaxUnaccepted, cfg.AcceptTimeout)
		}
	}
	for _, args := range [][]string{
		{"--max-unaccepted", "0"},
		{"--max-unaccepted", "-1"},
		{"--max-unaccepted", "many"},
		{"--accept-timeout", "0s"},
		{"--accept-timeout", "-1s"},
		{"--accept-timeout", "10"},
	} {
		if _, err := with(args...); err == nil {
			t.Errorf("%v: taken", args)
		}
	}
}
