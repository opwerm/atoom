//go:build linux

package harden

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"syscall"
	"testing"
)

// These tests stand a function of their own in for the handler of expvar: an import of expvar would register it on the default mux
// of the whole test binary. The tests with the real expvar are in internal/expvartest, a test binary of its own.

func fakeVars(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("vars")) }

func useFakeVars() (restore func()) {
	old := expvarFunc
	expvarFunc = runtime.FuncForPC(reflect.ValueOf(fakeVars).Pointer()).Name()
	return func() { expvarFunc = old }
}

// memoryRefusedWithVarsChild is a child in which every step before the memory lock succeeds, the default mux has what expvar puts
// there, and the memory step refuses.
func memoryRefusedWithVarsChild() {
	useFakeVars()
	http.HandleFunc(expvarPattern, fakeVars)
	mlockall = func(int) error { return syscall.EFAULT }
	before := http.DefaultServeMux
	_, err := Process()
	fmt.Println("error:", err)
	fmt.Println("SAME", http.DefaultServeMux == before)
	os.Exit(0)
}

func TestAProcessThatRefusesLeavesTheDefaultMux(t *testing.T) {
	cmd := runChildOutput(t, "memory-refused-with-vars")
	if cmd["SAME"] != "true" || cmd["error:"] == "<nil>" {
		t.Fatalf("the child printed %v, want an error and the same default mux", cmd)
	}
}

func TestTheDefaultMuxIsReplacedOnlyWhenTheVarsOfExpvarAreTheOnlyFinding(t *testing.T) {
	defer useFakeVars()()
	with := func(more ...string) *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc(expvarPattern, fakeVars)
		for _, p := range more {
			mux.HandleFunc(p, ok)
		}
		return mux
	}
	for name, mux := range map[string]*http.ServeMux{
		"alone":                 with(),
		"with other routes":     with("/api/", "GET /health"),
		"with a catch-all":      withCatchAll(with()),
		"with a POST at a path": with("POST /debug/vars"),
	} {
		replacement, _, err := judgeDefaultMux(mux)
		if err != nil || replacement == nil {
			t.Errorf("%s: replacement %v, error %v", name, replacement != nil, err)
			continue
		}
		if err := CheckNoDebug(replacement); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			for _, path := range []string{"/debug/vars", "/debug/%76ars"} {
				if got := status(t, replacement, method, path); got != http.StatusNotFound {
					t.Errorf("%s: %s %s is %d, want 404", name, method, path, got)
				}
			}
		}
	}
	answersEverything := with()
	answersEverything.HandleFunc("/", ok)
	refused := map[string]*http.ServeMux{
		"a handler without a method too": with("/debug/vars"),
		"a tree that holds it too":       with("/debug/"),
		"a tree under the path too":      with("/debug/vars/"),
		"a catch-all that answers 200":   answersEverything,
	}
	for _, p := range pprofPaths {
		refused[p] = with("GET " + p)
	}
	for name, mux := range refused {
		if replacement, _, err := judgeDefaultMux(mux); err == nil || replacement != nil {
			t.Errorf("%s: passed", name)
		}
	}
}

// The pages of x/net/trace, with stand-ins for their functions; the real ones are tested in the module that links them (otel).
func fakeRequests(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "not allowed", http.StatusUnauthorized)
}

func fakeEvents(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("events")) }

func useFakeTrace() (restore func()) {
	oldRequests, oldEvents := traceRequestsFunc, traceEventsFunc
	traceRequestsFunc = runtime.FuncForPC(reflect.ValueOf(fakeRequests).Pointer()).Name()
	traceEventsFunc = runtime.FuncForPC(reflect.ValueOf(fakeEvents).Pointer()).Name()
	return func() { traceRequestsFunc, traceEventsFunc = oldRequests, oldEvents }
}

func TestThePagesOfTraceAreHiddenAloneAndTogether(t *testing.T) {
	defer useFakeVars()()
	defer useFakeTrace()()
	requests := func(m *http.ServeMux) { m.HandleFunc(requestsPath, fakeRequests) }
	events := func(m *http.ServeMux) { m.HandleFunc(eventsPath, fakeEvents) }
	vars := func(m *http.ServeMux) { m.HandleFunc(expvarPattern, fakeVars) }
	for name, c := range map[string]struct {
		register []func(*http.ServeMux)
		hidden   string
	}{
		"requests alone": {[]func(*http.ServeMux){requests}, "/debug/requests of x/net/trace"},
		"events alone":   {[]func(*http.ServeMux){events}, "/debug/events of x/net/trace"},
		"both":           {[]func(*http.ServeMux){requests, events}, "/debug/requests and /debug/events of x/net/trace"},
		"with expvar": {[]func(*http.ServeMux){vars, requests, events},
			"/debug/vars of expvar, /debug/requests and /debug/events of x/net/trace"},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/", ok)
		for _, r := range c.register {
			r(mux)
		}
		replacement, hidden, err := judgeDefaultMux(mux)
		if err != nil || replacement == nil || hidden != c.hidden {
			t.Errorf("%s: replacement %v, hidden %q, error %v", name, replacement != nil, hidden, err)
			continue
		}
		for _, path := range []string{"/debug/vars", "/debug/requests", "/debug/%72equests", "/debug/events"} {
			if got := status(t, replacement, http.MethodGet, path); got != http.StatusNotFound {
				t.Errorf("%s: GET %s is %d, want 404", name, path, got)
			}
		}
		if got := status(t, replacement, http.MethodGet, "/api/"); got != http.StatusOK {
			t.Errorf("%s: GET /api/ is %d", name, got)
		}
	}
	for name, more := range map[string][]string{
		"another function":                  {requestsPath},
		"a handler with a method too":       {"", "GET " + eventsPath},
		"a tree under the path too":         {"", eventsPath + "/"},
		"a tree that holds it too":          {"", "/debug/"},
		"beside the pages, the profiler":    {"", "/debug/pprof/"},
		"a catch-all that answers any path": {"", "/"},
	} {
		mux := http.NewServeMux()
		if more[0] == "" {
			events(mux)
			mux.HandleFunc(more[1], ok)
		} else {
			mux.HandleFunc(more[0], ok)
		}
		if replacement, _, err := judgeDefaultMux(mux); err == nil || replacement != nil {
			t.Errorf("%s: passed", name)
		}
	}
}

// withCatchAll adds a catch-all that answers 404 for the debug paths.
func withCatchAll(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("/", http.NotFoundHandler())
	return mux
}

func status(t *testing.T, h http.Handler, method, target string) int {
	t.Helper()
	req, err := http.NewRequest(method, "http://harden.invalid"+target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	w := &probeWriter{header: http.Header{}}
	h.ServeHTTP(w, req)
	return w.statusOrOK()
}
