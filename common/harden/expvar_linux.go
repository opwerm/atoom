//go:build linux

package harden

import (
	"fmt"
	"net/http"
	"reflect"
	"runtime"
)

// The one debug endpoint that Process can take off the default mux: what package expvar registers on it when it is linked. The
// official OpenTelemetry and Prometheus libraries link expvar, so a host with telemetry has it whether it wants it or not.
const (
	varsPath      = "/debug/vars"
	expvarPattern = "GET " + varsPath
)

// expvarFunc is the name of the function that expvar registers. It is a name and not an import: an import of expvar would register it
// in every program that links this package. A test replaces it; the program never does.
var expvarFunc = "expvar.expvarHandler"

// pprofPaths are all the paths that net/http/pprof registers. CheckNoDebug asks about the first; Process asks about each.
var pprofPaths = []string{
	"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/profile", "/debug/pprof/symbol", "/debug/pprof/trace",
}

// judgeDefaultMux asks mux, the default mux, about every debug path. It returns an error when mux serves one, with one exception: when
// the only finding is the handler of expvar, it returns the mux that takes the place of mux and hides it, and that mux has passed
// CheckNoDebug. It changes nothing: the caller puts the new mux in place.
func judgeDefaultMux(mux *http.ServeMux) (replacement *http.ServeMux, err error) {
	for _, path := range pprofPaths {
		if err := checkPath(mux, path); err != nil {
			return nil, err
		}
	}
	found := checkPath(mux, varsPath)
	if found == nil {
		return nil, nil
	}
	if !onlyExpvar(mux) {
		return nil, found
	}
	replacement = withoutVars(mux)
	if err := CheckNoDebug(replacement); err != nil {
		return nil, fmt.Errorf("with %s of expvar hidden: %w", varsPath, err)
	}
	return replacement, nil
}

// onlyExpvar reports whether what mux has at /debug/vars is the handler of expvar under its own pattern, and nothing else behind it.
func onlyExpvar(mux *http.ServeMux) bool {
	req, err := http.NewRequest(http.MethodGet, "http://harden.invalid"+varsPath, http.NoBody)
	if err != nil {
		return false
	}
	h, pattern := mux.Handler(req)
	f, ok := h.(http.HandlerFunc)
	if pattern != expvarPattern || !ok {
		return false
	}
	if fn := runtime.FuncForPC(reflect.ValueOf(f).Pointer()); fn == nil || fn.Name() != expvarFunc {
		return false
	}
	// The GET pattern of expvar covers a handler for the same path that has no method, such as one for the tree "/debug/". A method that
	// nobody registers finds it.
	req.Method = "HARDEN"
	_, pattern = mux.Handler(req)
	return pattern == "" || patternPath(pattern) == "/"
}

// withoutVars is a mux that answers 404 for /debug/vars and passes every other request to old. A ServeMux cannot drop a pattern, so
// old stays behind it. It has the one pattern "/", and no pattern for /debug/vars: CheckNoDebug asks it, and it answers 404.
func withoutVars(old *http.ServeMux) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Path is decoded, so an escaped spelling of the path, which the old mux would route to expvar, is caught too.
		if r.URL.Path == varsPath {
			http.NotFound(w, r)
			return
		}
		old.ServeHTTP(w, r)
	})
	return mux
}
