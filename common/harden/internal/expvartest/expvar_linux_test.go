//go:build linux

// Package expvartest tests harden.Process in a program that links expvar. It is a test binary of its own, because linking expvar
// registers GET /debug/vars on the default mux of the whole binary.
package expvartest

import (
	_ "expvar" // what the OpenTelemetry and Prometheus libraries do to a program
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"atoom.id/common/harden"
)

// As in package harden: Process changes the process for good, so it runs in a child, this binary again.
const childEnv = "HARDEN_EXPVAR_CHILD"

// TestHelperProcess is the main of the child. In the parent (no marker) it does nothing.
func TestHelperProcess(*testing.T) {
	mode := os.Getenv(childEnv)
	if mode == "" {
		return
	}
	// Let the child lock memory where the hard limit allows it.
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
	http.HandleFunc("/before", answer)
	old := http.DefaultServeMux
	report, err := harden.Process()
	if err != nil {
		fmt.Println("RESULT", err)
		return
	}
	fmt.Println("RESULT ok")
	fmt.Println("REPORT", report.String())
	replaced := http.DefaultServeMux
	http.HandleFunc("/after", answer)
	old.HandleFunc("/after-old", answer)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("LISTEN", err)
		return
	}
	srv := &http.Server{} //nolint:gosec // a loopback server of a test
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()
	for _, path := range []string{"/debug/vars", "/debug/%76ars", "/before", "/after", "/after-old", "/debug/pprof/"} {
		res, err := http.Get("http://" + l.Addr().String() + path) //nolint:noctx // the loopback server above
		if err != nil {
			fmt.Println(path, err)
			continue
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if strings.Contains(string(body), "memstats") {
			fmt.Println(path, "the variables of expvar")
			continue
		}
		fmt.Println(path, res.StatusCode)
	}
	fmt.Println("CHECK-NEW", harden.CheckNoDebug(http.DefaultServeMux))
	fmt.Println("CHECK-OLD", harden.CheckNoDebug(old) != nil)

	_, err = harden.Process()
	fmt.Println("AGAIN", err)
	fmt.Println("KEPT", http.DefaultServeMux == replaced)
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

func TestCheckNoDebugStillRefusesTheMuxThatExpvarRegisteredOn(t *testing.T) {
	err := harden.CheckNoDebug(http.DefaultServeMux)
	if err == nil || !strings.Contains(err.Error(), `"GET /debug/vars"`) {
		t.Fatalf("CheckNoDebug = %v, want a refusal that names the pattern of expvar", err)
	}
}

func TestProcessHidesTheVarsOfExpvar(t *testing.T) {
	c := runChild(t, "serve")
	if strings.HasPrefix(c["RESULT"], "harden: "+harden.StepMemoryLock+":") {
		t.Skipf("SKIP: mlockall is not allowed here, the host has swap and so may the cgroup: %s", c["RESULT"])
	}
	if c["RESULT"] != "ok" {
		t.Fatalf("Process in the child: %s", c["RESULT"])
	}
	for k, want := range map[string]string{
		"/debug/vars": "404", "/debug/%76ars": "404", "/debug/pprof/": "404",
		"/before": "200", "/after": "200", "/after-old": "200",
		"CHECK-NEW": "<nil>", "CHECK-OLD": "true", "AGAIN": "<nil>", "KEPT": "true",
	} {
		if c[k] != want {
			t.Errorf("%s: %q, want %q", k, c[k], want)
		}
	}
	if !strings.Contains(c["REPORT"], "/debug/vars of expvar hidden") {
		t.Errorf("the report %q does not say that the variables are hidden", c["REPORT"])
	}
}

func TestProcessRefusesExpvarWithAnotherFinding(t *testing.T) {
	// The patterns of pprof are those that net/http/pprof registers: linking it here would put it in every child.
	for pattern, names := range map[string]string{
		"GET /debug/pprof/":        "/debug/pprof/",
		"GET /debug/pprof/cmdline": "/debug/pprof/cmdline",
		"GET /debug/pprof/profile": "/debug/pprof/profile",
		"GET /debug/pprof/symbol":  "/debug/pprof/symbol",
		"GET /debug/pprof/trace":   "/debug/pprof/trace",
		"/debug/vars":              "/debug/vars",
		"/debug/":                  "/debug/",
		"/":                        "/debug/pprof/",
	} {
		got := runChild(t, "with:"+pattern)["RESULT"]
		if !strings.HasPrefix(got, "harden: "+harden.StepNoDebug+":") || !strings.Contains(got, names) {
			t.Errorf("%s: Process = %s, want a refusal of step %s that names %s", pattern, got, harden.StepNoDebug, names)
		}
	}
}
