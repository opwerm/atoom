package otel

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The settings are the standard environment variables of OpenTelemetry. This file reads them with pure functions, because the Go
// libraries read none of the variables that switch a signal off, and send to localhost when no address is set. So an exporter is
// made only for a signal that these functions say is on. Every error names the variable and never its value: an address or a
// header can hold a secret.

const (
	signalLogs    = "LOGS"
	signalMetrics = "METRICS"
	signalTraces  = "TRACES"

	envDisabled = "OTEL_SDK_DISABLED"
	envPrefix   = "OTEL_EXPORTER_OTLP_"

	protocolHTTPProtobuf = "http/protobuf"

	// defaultTimeout is the time limit of one request, when OTEL_EXPORTER_OTLP_TIMEOUT is not set.
	defaultTimeout = 10 * time.Second
)

// target is where one signal is sent. The zero value is a signal that is not sent.
type target struct {
	// endpoint is the full address of the requests, or nil when the signal is not sent.
	endpoint *url.URL
	timeout  time.Duration
	// ca, cert and key are the files of OTEL_EXPORTER_OTLP_CERTIFICATE, _CLIENT_CERTIFICATE and _CLIENT_KEY, or "". The variable
	// names are kept beside them for an error.
	ca, cert, key          string
	caVar, certVar, keyVar string
}

func (t target) sends() bool { return t.endpoint != nil }

// settings are the settings of the three signals.
type settings struct {
	disabled              bool
	logs, metrics, traces target
}

// readSettings reads the variables through getenv. allowPlain lets an address with http name a host that is not loopback.
func readSettings(getenv func(string) string, allowPlain bool) (settings, error) {
	var s settings
	// The specification: only "true", in any case, is true.
	if strings.EqualFold(getenv(envDisabled), "true") {
		s.disabled = true
		return s, nil
	}
	// The base address is checked also when every signal has its own.
	if _, err := address(getenv, envPrefix+"ENDPOINT"); err != nil {
		return s, err
	}
	var err error
	if s.logs, err = readTarget(getenv, signalLogs, allowPlain); err != nil {
		return settings{}, err
	}
	if s.metrics, err = readTarget(getenv, signalMetrics, allowPlain); err != nil {
		return settings{}, err
	}
	if s.traces, err = readTarget(getenv, signalTraces, allowPlain); err != nil {
		return settings{}, err
	}
	return s, nil
}

// readTarget reads what one signal needs.
func readTarget(getenv func(string) string, signal string, allowPlain bool) (target, error) {
	var t target
	on, err := exporterOn(getenv, signal)
	if err != nil {
		return t, err
	}
	if err := checkProtocol(getenv, signal); err != nil {
		return t, err
	}
	// The address of the signal is used as it is; the base address gets the path of the signal. An empty variable is not set.
	name := envPrefix + signal + "_ENDPOINT"
	u, err := address(getenv, name)
	if err != nil {
		return t, err
	}
	switch {
	case u != nil:
		if u.Path == "" {
			u.Path = "/"
		}
	default:
		name = envPrefix + "ENDPOINT"
		if u, err = address(getenv, name); err != nil {
			return t, err
		}
		if u != nil {
			u = u.JoinPath("v1", strings.ToLower(signal))
		}
	}
	if u == nil || !on {
		return t, nil
	}
	if u.Scheme == "http" && !allowPlain && !loopback(u.Hostname()) {
		return t, fmt.Errorf("otel: %s: http to a host that is not loopback needs the main's leave (Options.AllowPlainHTTP)", name)
	}
	t.endpoint = u
	t.timeout = defaultTimeout
	if v, from := first(getenv, signal, "TIMEOUT"); v != "" {
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ms <= 0 || ms > int64(time.Hour/time.Millisecond) {
			return target{}, fmt.Errorf("otel: %s is a number of milliseconds above 0", from)
		}
		t.timeout = time.Duration(ms) * time.Millisecond
	}
	t.ca, t.caVar = first(getenv, signal, "CERTIFICATE")
	// A client certificate is a pair: that of the signal, else the general one.
	for _, p := range []string{envPrefix + signal + "_", envPrefix} {
		cert, key := getenv(p+"CLIENT_CERTIFICATE"), getenv(p+"CLIENT_KEY")
		if cert == "" && key == "" {
			continue
		}
		if cert == "" || key == "" {
			return target{}, fmt.Errorf("otel: %sCLIENT_CERTIFICATE and %sCLIENT_KEY are set together", p, p)
		}
		t.cert, t.key, t.certVar, t.keyVar = cert, key, p+"CLIENT_CERTIFICATE", p+"CLIENT_KEY"
		break
	}
	// The libraries refuse this too, with an error that does not name the variable.
	if u.Scheme == "http" && (t.ca != "" || t.cert != "") {
		from := t.caVar
		if t.ca == "" {
			from = t.certVar
		}
		return target{}, fmt.Errorf("otel: %s is set, and the address of %s is http", from, strings.ToLower(signal))
	}
	return t, nil
}

// first is the value of OTEL_EXPORTER_OTLP_<signal>_<what>, else of OTEL_EXPORTER_OTLP_<what>, with the name that gave it.
func first(getenv func(string) string, signal, what string) (value, name string) {
	for _, n := range []string{envPrefix + signal + "_" + what, envPrefix + what} {
		if v := getenv(n); v != "" {
			return v, n
		}
	}
	return "", ""
}

// exporterOn reads OTEL_<signal>_EXPORTER. Logs and metrics are on unless it is "none". Traces are on only when it is "otlp": the
// specification makes "otlp" the default, and atoom does not.
func exporterOn(getenv func(string) string, signal string) (bool, error) {
	name := "OTEL_" + signal + "_EXPORTER"
	switch v := getenv(name); {
	case v == "":
		return signal != signalTraces, nil
	case strings.EqualFold(v, "otlp"):
		return true, nil
	case strings.EqualFold(v, "none"):
		return false, nil
	}
	return false, fmt.Errorf("otel: %s is otlp or none", name)
}

// checkProtocol refuses every protocol but HTTP with Protobuf.
func checkProtocol(getenv func(string) string, signal string) error {
	if v, from := first(getenv, signal, "PROTOCOL"); v != "" && v != protocolHTTPProtobuf {
		return fmt.Errorf("otel: %s is %s: no other protocol is built in", from, protocolHTTPProtobuf)
	}
	return nil
}

// address reads an address: nil when the variable is unset or empty.
func address(getenv func(string) string, name string) (*url.URL, error) {
	v := getenv(name)
	if v == "" {
		return nil, nil
	}
	u, err := url.Parse(v)
	// The error of url.Parse quotes the address, which may hold a password: it is not passed on.
	switch {
	case err != nil:
		return nil, fmt.Errorf("otel: %s cannot be read as an address", name)
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("otel: %s is an http or https address", name)
	case u.Opaque != "" || u.Hostname() == "":
		return nil, fmt.Errorf("otel: %s names no host", name)
	case u.User != nil:
		return nil, fmt.Errorf("otel: %s holds no user or password", name)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, errors.New("otel: " + name + " holds no query or fragment")
	}
	return u, nil
}

// loopback reports whether host is localhost or a loopback address. A name such as localhost is checked again at the address it
// resolves to (client.go).
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
