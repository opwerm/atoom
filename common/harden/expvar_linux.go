//go:build linux

package harden

import (
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
)

// The debug pages that Process can take off the default mux: what package expvar and package golang.org/x/net/trace register on it
// when they are linked. The official OpenTelemetry and Prometheus libraries link expvar, and gRPC, which the exporter of traces
// brings, links x/net/trace, so a host with telemetry has them whether it wants them or not.
const (
	varsPath      = "/debug/vars"
	expvarPattern = "GET " + varsPath
	requestsPath  = "/debug/requests"
	eventsPath    = "/debug/events"
)

// The names of the functions that the two packages register. They are names and not imports: an import would register the page in
// every program that links this package. A test replaces them; the program never does.
var (
	expvarFunc        = "expvar.expvarHandler"
	traceRequestsFunc = "golang.org/x/net/trace.Traces"
	traceEventsFunc   = "golang.org/x/net/trace.Events"
)

// hideable is one page that can be hidden: its path, the pattern its package registers, the function behind it and the package.
type hideable struct {
	path, pattern, function, owner string
}

func hideablePages() []hideable {
	return []hideable{
		{varsPath, expvarPattern, expvarFunc, "expvar"},
		{requestsPath, requestsPath, traceRequestsFunc, "x/net/trace"},
		{eventsPath, eventsPath, traceEventsFunc, "x/net/trace"},
	}
}

// pprofPaths are all the paths that net/http/pprof registers. CheckNoDebug asks about the first; Process asks about each.
var pprofPaths = []string{
	"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/profile", "/debug/pprof/symbol", "/debug/pprof/trace",
}

// judgeDefaultMux asks mux, the default mux, about every debug path. It returns an error when mux serves one, with one exception: a
// page whose only handler is that of expvar or of x/net/trace. For those it returns the mux that takes the place of mux and hides
// them, which has passed CheckNoDebug, and a text that says which. It changes nothing: the caller puts the new mux in place.
func judgeDefaultMux(mux *http.ServeMux) (replacement *http.ServeMux, hidden string, err error) {
	for _, path := range pprofPaths {
		if err := checkPath(mux, path); err != nil {
			return nil, "", err
		}
	}
	var pages []hideable
	for _, p := range hideablePages() {
		found := checkPath(mux, p.path)
		if found == nil {
			continue
		}
		if !onlyPage(mux, p) {
			return nil, "", found
		}
		pages = append(pages, p)
	}
	if len(pages) == 0 {
		return nil, "", nil
	}
	replacement = without(mux, pages)
	if err := CheckNoDebug(replacement); err != nil {
		return nil, "", fmt.Errorf("with %s hidden: %w", describe(pages), err)
	}
	return replacement, describe(pages), nil
}

// describe names the pages by package: "/debug/vars of expvar, /debug/requests and /debug/events of x/net/trace".
func describe(pages []hideable) string {
	var out []string
	for i := 0; i < len(pages); {
		j := i + 1
		paths := []string{pages[i].path}
		for ; j < len(pages) && pages[j].owner == pages[i].owner; j++ {
			paths = append(paths, pages[j].path)
		}
		out = append(out, strings.Join(paths, " and ")+" of "+pages[i].owner)
		i = j
	}
	return strings.Join(out, ", ")
}

// onlyPage reports whether what mux has at the path of p is the handler of its package under its own pattern, and nothing else
// behind it.
func onlyPage(mux *http.ServeMux, p hideable) bool {
	req, err := http.NewRequest(http.MethodGet, "http://harden.invalid"+p.path, http.NoBody)
	if err != nil {
		return false
	}
	h, pattern := mux.Handler(req)
	f, ok := h.(http.HandlerFunc)
	if pattern != p.pattern || !ok {
		return false
	}
	if fn := runtime.FuncForPC(reflect.ValueOf(f).Pointer()); fn == nil || fn.Name() != p.function {
		return false
	}
	// The pattern of the package covers other handlers: the "GET ..." of expvar covers one for the same path that has no method,
	// and an exact path covers a tree such as "/debug/". A method that nobody registers finds the first, a path below finds a tree
	// under the page.
	req.Method = "HARDEN"
	if _, pattern = mux.Handler(req); pattern != p.pattern && pattern != "" && patternPath(pattern) != "/" {
		return false
	}
	req.URL.Path += "/x"
	_, pattern = mux.Handler(req)
	return pattern == "" || patternPath(pattern) == "/"
}

// without is a mux that answers 404 for the paths of pages and passes every other request to old. A ServeMux cannot drop a pattern,
// so old stays behind it. It has the one pattern "/", and none for the hidden paths: CheckNoDebug asks it, and it answers 404.
func without(old *http.ServeMux, pages []hideable) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Path is decoded, so an escaped spelling of a path, which the old mux would route to the page, is caught too.
		if slices.ContainsFunc(pages, func(p hideable) bool { return r.URL.Path == p.path }) {
			http.NotFound(w, r)
			return
		}
		old.ServeHTTP(w, r)
	})
	return mux
}
