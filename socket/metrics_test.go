package socket

import (
	"context"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func metricsFlag(t *testing.T, args ...string) (*Metrics, error) {
	t.Helper()
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	m := &Metrics{}
	m.Register(fs)
	return m, fs.Parse(args)
}

func TestMetricsFlag(t *testing.T) {
	for _, bad := range []string{"", "unix:", "9100", "host", "host:"} {
		if _, err := metricsFlag(t, "--metrics", bad); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	m, err := metricsFlag(t)
	if err != nil || m.Wanted() {
		t.Fatalf("without the flag: wanted %v, %v", m.Wanted(), err)
	}
	stop, err := m.Serve(nil)
	if err != nil {
		t.Fatal(err)
	}
	stop()
}

func TestMetricsListener(t *testing.T) {
	dir, err := os.MkdirTemp("", "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "m")
	m, err := metricsFlag(t, "--metrics", "unix:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := m.Serve(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the page") }))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the socket: %v, %v", fi, err)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	defer client.CloseIdleConnections()
	for _, tc := range []struct {
		method, path, body string
		header             int
		status             int
	}{
		{method: "GET", path: "/metrics", status: 200},
		{method: "HEAD", path: "/metrics", status: 405},
		{method: "POST", path: "/metrics", status: 405},
		{method: "GET", path: "/metrics", body: "x", status: 413},
		{method: "GET", path: "/", status: 404},
		{method: "GET", path: "/debug/pprof/", status: 404},
		{method: "GET", path: "/metrics", header: 2 * metricsHeaderBytes, status: 431},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, "http://metrics"+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if tc.header != 0 {
			req.Header.Set("X-Long", strings.Repeat("a", tc.header))
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(tc, err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != tc.status || (tc.status == 200) != (string(body) == "the page") {
			t.Errorf("%s %s: %d %q, want %d", tc.method, tc.path, res.StatusCode, body, tc.status)
		}
	}
	stop()
	if _, err := os.Lstat(path); err == nil {
		t.Error("the socket is left behind")
	}
}
