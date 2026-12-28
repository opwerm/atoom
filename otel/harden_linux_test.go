//go:build linux

package otel_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"atoom.id/common/harden"
	"atoom.id/otel"
)

const childEnv = "ATOOM_OTEL_HARDEN_CHILD"

// TestHelperProcess is the main of the child: harden.Process changes the process for good. In the parent it does nothing.
func TestHelperProcess(*testing.T) {
	if os.Getenv(childEnv) == "" {
		return
	}
	// Let the child lock memory where the hard limit allows it.
	const rlimitMemlock = 8
	var l syscall.Rlimit
	if err := syscall.Getrlimit(rlimitMemlock, &l); err == nil && l.Cur != l.Max {
		l.Cur = l.Max
		_ = syscall.Setrlimit(rlimitMemlock, &l)
	}
	hardened()
	os.Exit(0)
}

// hardened hardens, starts the telemetry, serves the default mux and prints what it saw.
func hardened() {
	if _, err := harden.Process(); err != nil {
		fmt.Println("RESULT", err)
		return
	}
	fmt.Println("RESULT ok")
	ctx := context.Background()
	t, err := otel.Start(ctx, otel.Options{Service: "atoom-test", Prometheus: true})
	if err != nil {
		fmt.Println("START", err)
		return
	}
	t.Logger().Info("one line")
	mux := http.DefaultServeMux
	mux.Handle("/metrics", t.MetricsHandler())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("LISTEN", err)
		return
	}
	srv := &http.Server{} //nolint:gosec // a loopback server of a test
	go func() { _ = srv.Serve(l) }()
	for _, path := range []string{"/debug/vars", "/debug/pprof/", "/metrics"} {
		res, err := http.Get("http://" + l.Addr().String() + path) //nolint:noctx // the loopback server above
		if err != nil {
			fmt.Println(path, err)
			continue
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		fmt.Println(path, res.StatusCode)
	}
	t.Shutdown(ctx)
	_ = srv.Close()
	fmt.Println("END ok")
}

// A program that hardens and takes this module starts, and serves no /debug/vars, though the libraries link expvar.
func TestAHardenedProgramStarts(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(collector.Close)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$") //nolint:gosec // this test binary again, as its own child
	cmd.Env = append(os.Environ(), childEnv+"=1", "OTEL_EXPORTER_OTLP_ENDPOINT="+collector.URL, "OTEL_TRACES_EXPORTER=otlp")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child failed: %v\n%s", err, out)
	}
	c := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, " "); ok {
			c[k] = v
		}
	}
	if strings.HasPrefix(c["RESULT"], "harden: "+harden.StepMemoryLock+":") {
		t.Skipf("SKIP: mlockall is not allowed here, the host has swap and so may the cgroup: %s", c["RESULT"])
	}
	for k, want := range map[string]string{"RESULT": "ok", "/debug/vars": "404", "/debug/pprof/": "404", "/metrics": "200", "END": "ok"} {
		if c[k] != want {
			t.Errorf("%s: %q, want %q\n%s", k, c[k], want, out)
		}
	}
}
