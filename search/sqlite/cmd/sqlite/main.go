// Command sqlite is the thin main of the SQLite search driver: it serves the two sides of the search port over one file, each on a UNIX
// socket, and does nothing else. The library (atoom.id/search/sqlite) is the driver; a Go program links it instead and needs no socket.
//
//	sqlite serve --db PATH --declaration FILE --socket PATH --read-socket PATH [--readers N]
//	             [--allow-uid UID]... [--read-allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	             [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	sqlite version  (also --version)
//
// The declaration is the JSON form of atoom.search.v1alpha1.Declaration. serve makes the file if it is absent and refuses one of another
// build (exit 3). The sockets are guarded (atoom.id/socket, docs/socket-guard.md). The exit status is 0 on success, 1 on a failure, 2 on a
// usage error, 3 for a file of another build.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"atoom.id/otel"
	"atoom.id/search/engine"
	"atoom.id/search/engine/host"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/search/sqlite"
	atoomsocket "atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: sqlite serve|version")
		return 2
	}
	switch args[0] {
	case "version", "--version":
		_, _ = fmt.Fprintln(stdout, host.Version(version))
		return 0
	case "serve":
		return serve(args[1:], stderr)
	}
	_, _ = fmt.Fprintf(stderr, "sqlite: unknown command %q (serve or version)\n", args[0])
	return 2
}

func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("sqlite serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f host.Flags
	f.Register(fs)
	path := fs.String("db", "", "the database file (required)")
	readers := fs.Int("readers", 0, "how many queries run at once; 0 is 4")
	tel := otel.Options{
		Service: "atoom-search-sqlite",
		Version: host.Version(version),
		Ports: &otel.Ports{Serves: []string{
			searchv1alpha1connect.SearchWriteServiceName, searchv1alpha1connect.SearchReadServiceName,
		}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fail := func(code int, err error) int {
		_, _ = fmt.Fprintln(stderr, "sqlite serve:", err)
		return code
	}
	if *path == "" || *readers < 0 || fs.NArg() != 0 {
		return fail(2, errors.New("--db is required, --readers is not below 0, and there are no arguments"))
	}
	h, err := f.New()
	if err != nil {
		return fail(2, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		d, err := sqlite.Open(ctx, sqlite.Options{Path: *path, Schema: h.Schema, WordLists: h.WordLists, Readers: *readers})
		if errors.Is(err, engine.ErrWords) {
			return fail(2, err)
		}
		if errors.Is(err, engine.ErrBuild) {
			return fail(3, err)
		}
		if err != nil {
			return fail(1, err)
		}
		if err := errors.Join(h.Serve(ctx, d.Service), d.Close()); err != nil {
			return fail(1, err)
		}
		return 0
	})
}
