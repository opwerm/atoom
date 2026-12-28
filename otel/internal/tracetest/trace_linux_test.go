//go:build linux

// Package tracetest tests harden.Process in a program that links the real golang.org/x/net/trace, and expvar. It is a test binary of
// its own, because linking them registers debug pages on the default mux of the whole binary. It is in this module, which links both,
// so that atoom.id/common needs neither.
package tracetest

import (
	_ "expvar"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	_ "golang.org/x/net/trace" // what gRPC does to a program

	"atoom.id/common/harden"
)

// harden.Process changes the process for good, so it runs in a child, this binary again.
const childEnv = "HARDEN_TRACE_CHILD"

var pages = []string{"/debug/requests", "/debug/events", "/debug/vars"}

// TestHelperProcess is the main of the child. In the parent (no marker) it does nothing.
func TestHelperProcess(*testing.T) {
	mode := os.Getenv(childEnv)
	if mode == "" {
		return
	}
	const rlimitMemlock = 8
	var l syscall.Rlimit
	if err := syscall.Getrlimit(rlimitMemlock, &l); err == nil && l.Cur != l.Max {
		l.Cur = l.Max
		_ = syscall.Setrlimit(rlimitMemlock, &l)
	}
	if pattern, ok := strings.CutPrefix(mode, "with:"); ok {
		http.HandleFunc(pattern, answer)
		_, err := harden.Process()
		fmt.Println("RESULT", err)
		os.Exit(0)
	}
	serve()
	os.Exit(0)
}

func answer(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("here")) }

// serve hardens the process and then asks a server with a nil Handler.
func serve() {
	old := http.DefaultServeMux
	report, err := harden.Process()
	if err != nil {
		fmt.Println("RESULT", err)
		return
	}
	fmt.Println("RESULT ok")
	fmt.Println("REPORT", report.String())
	http.HandleFunc("/after", answer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("LISTEN", err)
		return
	}
	srv := &http.Server{} //nolint:gosec // a loopback server of a test
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()
	for _, path := range append([]string{"/after"}, pages...) {
		res, err := http.Get("http://" + l.Addr().String() + path) //nolint:noctx // the loopback server above
		if err != nil {
			fmt.Println(path, err)
			continue
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		fmt.Println(path, res.StatusCode)
	}
	fmt.Println("CHECK-NEW", harden.CheckNoDebug(http.DefaultServeMux))
	fmt.Println("CHECK-OLD", harden.CheckNoDebug(old) != nil)
}

func mustURL(t *testing.T, path string) *url.URL {
	t.Helper()
	u, err := url.Parse("http://harden.invalid" + path)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// runChild returns what the child printed, by the first word of each line.
func runChild(t *testing.T, mode string) map[string]string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$") //nolint:gosec // this test binary again, as its own child
	cmd.Env = append(os.Environ(), childEnv+"="+mode)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child (%s) failed: %v\n%s", mode, err, out)
	}
	c := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, " "); ok {
			c[k] = v
		}
	}
	return c
}

func TestCheckNoDebugRefusesTheMuxThatTraceRegisteredOn(t *testing.T) {
	for _, path := range pages {
		mux := http.NewServeMux()
		h, pattern := http.DefaultServeMux.Handler(&http.Request{Method: http.MethodGet, URL: mustURL(t, path)})
		if pattern == "" {
			t.Fatalf("%s is not registered: the test tests nothing", path)
		}
		mux.Handle(pattern, h)
		if err := harden.CheckNoDebug(mux); err == nil {
			t.Errorf("%s passed", path)
		}
	}
}

func TestProcessHidesThePagesOfTrace(t *testing.T) {
	c := runChild(t, "serve")
	if strings.HasPrefix(c["RESULT"], "harden: "+harden.StepMemoryLock+":") {
		t.Skipf("SKIP: mlockall is not allowed here, the host has swap and so may the cgroup: %s", c["RESULT"])
	}
	if c["RESULT"] != "ok" {
		t.Fatalf("Process in the child: %s", c["RESULT"])
	}
	for k, want := range map[string]string{
		"/debug/requests": "404", "/debug/events": "404", "/debug/vars": "404", "/after": "200", "CHECK-NEW": "<nil>", "CHECK-OLD": "true",
	} {
		if c[k] != want {
			t.Errorf("%s: %q, want %q", k, c[k], want)
		}
	}
	const want = "/debug/vars of expvar, /debug/requests and /debug/events of x/net/trace hidden"
	if !strings.Contains(c["REPORT"], want) {
		t.Errorf("the report %q does not say %q", c["REPORT"], want)
	}
}

func TestProcessRefusesTraceWithAnotherFinding(t *testing.T) {
	// The patterns of pprof are those that net/http/pprof registers: linking it here would put it in every child.
	for pattern, names := range map[string]string{
		"GET /debug/pprof/":   "/debug/pprof/",
		"GET /debug/requests": "/debug/requests",
		"/debug/events/":      "/debug/events",
		"/debug/":             "/debug/",
	} {
		got := runChild(t, "with:"+pattern)["RESULT"]
		if !strings.HasPrefix(got, "harden: "+harden.StepNoDebug+":") || !strings.Contains(got, names) {
			t.Errorf("%s: Process = %s, want a refusal of step %s that names %s", pattern, got, harden.StepNoDebug, names)
		}
	}
}
