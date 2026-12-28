package otel

import (
	"strings"
	"testing"
	"time"
)

func read(env map[string]string, allowPlain bool) (settings, error) {
	return readSettings(func(n string) string { return env[n] }, allowPlain)
}

func where(t target) string {
	if !t.sends() {
		return "-"
	}
	return t.endpoint.String()
}

func TestSettings(t *testing.T) {
	const base = "OTEL_EXPORTER_OTLP_ENDPOINT"
	for name, c := range map[string]struct {
		env  map[string]string
		want string // logs metrics traces
	}{
		"nothing":              {nil, "- - -"},
		"a base":               {map[string]string{base: "http://localhost:4318"}, "http://localhost:4318/v1/logs http://localhost:4318/v1/metrics -"},
		"a base with a path":   {map[string]string{base: "https://c.invalid/otlp/"}, "https://c.invalid/otlp/v1/logs https://c.invalid/otlp/v1/metrics -"},
		"traces":               {map[string]string{base: "https://c.invalid", "OTEL_TRACES_EXPORTER": "otlp"}, "https://c.invalid/v1/logs https://c.invalid/v1/metrics https://c.invalid/v1/traces"},
		"traces none":          {map[string]string{base: "https://c.invalid", "OTEL_TRACES_EXPORTER": "none", "OTEL_LOGS_EXPORTER": "None"}, "- https://c.invalid/v1/metrics -"},
		"of a signal alone":    {map[string]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "https://m.invalid"}, "- https://m.invalid/ -"},
		"of a signal first":    {map[string]string{base: "https://c.invalid", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://127.0.0.1:1/x"}, "http://127.0.0.1:1/x https://c.invalid/v1/metrics -"},
		"loopback of IPv6":     {map[string]string{base: "http://[::1]:4318"}, "http://[::1]:4318/v1/logs http://[::1]:4318/v1/metrics -"},
		"disabled":             {map[string]string{base: "nonsense", "OTEL_SDK_DISABLED": "True"}, "- - -"},
		"disabled is not true": {map[string]string{base: "https://c.invalid", "OTEL_SDK_DISABLED": "1"}, "https://c.invalid/v1/logs https://c.invalid/v1/metrics -"},
		"the protocol":         {map[string]string{base: "https://c.invalid", "OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf"}, "https://c.invalid/v1/logs https://c.invalid/v1/metrics -"},
		"a protocol replaced": {map[string]string{
			"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL": "http/protobuf",
			"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL": "http/protobuf", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "http/protobuf",
		}, "- - -"},
	} {
		s, err := read(c.env, false)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := where(s.logs) + " " + where(s.metrics) + " " + where(s.traces); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestSettingsThatAreRefused(t *testing.T) {
	const base = "OTEL_EXPORTER_OTLP_ENDPOINT"
	const secret = "s3cret"
	for name, c := range map[string]struct {
		env   map[string]string
		names string
	}{
		"no scheme":           {map[string]string{base: secret + ":4318"}, base},
		"another scheme":      {map[string]string{base: "grpc://" + secret}, base},
		"not an address":      {map[string]string{base: "http://[" + secret}, base},
		"a password":          {map[string]string{base: "https://u:" + secret + "@c.invalid"}, base},
		"a user":              {map[string]string{base: "https://" + secret + "@c.invalid"}, base},
		"a query":             {map[string]string{base: "https://c.invalid?key=" + secret}, base},
		"no host":             {map[string]string{base: "https:///" + secret}, base},
		"of a signal":         {map[string]string{base: "https://c.invalid", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": secret}, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"},
		"the base under them": {map[string]string{base: secret, "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://c.invalid"}, base},
		"plain http":          {map[string]string{base: "http://" + secret + ".invalid"}, base},
		"logs exporter":       {map[string]string{"OTEL_LOGS_EXPORTER": secret}, "OTEL_LOGS_EXPORTER"},
		"metrics exporter":    {map[string]string{"OTEL_METRICS_EXPORTER": "prometheus"}, "OTEL_METRICS_EXPORTER"},
		"traces exporter":     {map[string]string{"OTEL_TRACES_EXPORTER": "console"}, "OTEL_TRACES_EXPORTER"},
		"the protocol":        {map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"}, "OTEL_EXPORTER_OTLP_PROTOCOL"},
		"a signal's protocol": {map[string]string{"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "http/json"}, "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"},
		"a time limit":        {map[string]string{base: "https://c.invalid", "OTEL_EXPORTER_OTLP_TIMEOUT": "10s"}, "OTEL_EXPORTER_OTLP_TIMEOUT"},
		"no time":             {map[string]string{base: "https://c.invalid", "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT": "0"}, "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT"},
		"a certificate with no key": {
			map[string]string{base: "https://c.invalid", "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE": secret}, "OTEL_EXPORTER_OTLP_CLIENT_KEY",
		},
		"a certificate and http": {
			map[string]string{base: "http://localhost:1", "OTEL_EXPORTER_OTLP_CERTIFICATE": secret}, "OTEL_EXPORTER_OTLP_CERTIFICATE",
		},
	} {
		_, err := read(c.env, false)
		switch {
		case err == nil:
			t.Errorf("%s: taken", name)
		case !strings.Contains(err.Error(), c.names):
			t.Errorf("%s: %v does not name %s", name, err, c.names)
		case strings.Contains(err.Error(), secret):
			t.Errorf("%s: %v holds the value", name, err)
		}
	}
}

func TestTimeLimits(t *testing.T) {
	s, err := read(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://c.invalid", "OTEL_EXPORTER_OTLP_TIMEOUT": "2000", "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT": "300",
	}, false)
	if err != nil || s.logs.timeout != 300*time.Millisecond || s.metrics.timeout != 2*time.Second {
		t.Fatalf("logs %s, metrics %s, %v", s.logs.timeout, s.metrics.timeout, err)
	}
	if s, err = read(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://c.invalid"}, false); err != nil || s.logs.timeout != 10*time.Second {
		t.Fatalf("the default is %s, %v", s.logs.timeout, err)
	}
}
