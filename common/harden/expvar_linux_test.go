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
		replacement, err := judgeDefaultMux(mux)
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
		if replacement, err := judgeDefaultMux(mux); err == nil || replacement != nil {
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
