// Command fs is the thin main of the local directory driver of the large file port: it serves it on a UNIX socket, and does nothing
// else. The library (atoom.id/largefile/fs) is the driver.
//
//	fs [serve] --socket PATH --root DIR [--max-file-bytes N] [--upload-idle D] [--upload-max D] [--download-idle D]
//	           [--allow-delete] [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	           [--allow-memory-read-by-same-user]
//	           [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	fs version  (also --version)
//
// The flags and their defaults are in the driver's README. The socket is guarded (atoom.id/socket, docs/socket-guard.md): mode 0600
// and the uid of the process by default. The exit status is 0 on success, 1 on a failure and 2 on a usage error.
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
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"atoom.id/common/nodump"
	"atoom.id/common/place"
	"atoom.id/largefile/fs"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch {
	case verb == "version" || verb == "--version":
		_, _ = fmt.Fprintln(stdout, versionString())
		return 0
	case verb == "serve":
		return serve(ctx, args[1:], stderr)
	case strings.HasPrefix(verb, "-"):
		// A container names flags alone.
		return serve(ctx, args, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: fs serve|version")
	return 2
}

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

// telemetry is what the program says about itself to atoom.id/otel, and what its flags say about it.
type telemetry struct {
	options otel.Options
	metrics atoomsocket.Metrics
}

// settings reads the flags of serve into the options of the driver, the configuration of the socket and the telemetry.
func settings(args []string, accepts *nodump.Options, tel *telemetry, allowDelete *bool, stderr io.Writer) (fs.Options, atoomsocket.Config, error) {
	f := flag.NewFlagSet("fs serve", flag.ContinueOnError)
	f.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(f)
	accepts.Register(f)
	tel.metrics.Register(f)
	tel.options.Register(f)
	socket := f.String("socket", "", "the UNIX socket to serve on (required)")
	var o fs.Options
	f.StringVar(&o.Root, "root", "", "the directory the files are kept in, of this user, mode 0750 or closer (required)")
	f.Int64Var(&o.MaxFileBytes, "max-file-bytes", fs.DefaultMaxFileBytes, "the largest file of one Create")
	f.DurationVar(&o.Limits.UploadIdle, "upload-idle", 0, "the longest one read of an upload may wait; 0 is 30s")
	f.DurationVar(&o.Limits.UploadMax, "upload-max", 0, "the longest a whole upload may take; 0 is 6h")
	f.DurationVar(&o.Limits.DownloadIdle, "download-idle", 0, "the longest one write of a download may wait; 0 is 2m")
	f.BoolVar(allowDelete, "allow-delete", false, "serve the delete service too: without it nothing can be deleted")
	if err := f.Parse(args); err != nil {
		return o, atoomsocket.Config{}, err
	}
	switch {
	case *socket == "" || o.Root == "" || f.NArg() != 0:
		return o, atoomsocket.Config{}, errors.New("--socket and --root are required, and there are no arguments")
	case o.MaxFileBytes <= 0:
		return o, atoomsocket.Config{}, errors.New("--max-file-bytes is not a positive number")
	}
	cfg, err := guard.Config(*socket)
	return o, cfg, err
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	accepts := nodump.Options{Place: place.Here()}
	tel := telemetry{options: otel.Options{
		Service: "atoom-largefile-fs",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{largefilev1alpha1connect.LargeFileServiceName}},
	}}
	var allowDelete bool
	o, cfg, err := settings(args, &accepts, &tel, &allowDelete, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "fs serve:", err)
		return 2
	}
	if allowDelete {
		tel.options.Ports.Serves = append(tel.options.Ports.Serves, largefilev1alpha1connect.LargeFileDeleteServiceName)
	}
	// No core dump holds a byte of a file, and no other process of this user reads this one's memory or open files.
	missing, err := nodump.ProcessWith(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if missing {
		_, _ = fmt.Fprintln(stderr, "fs:", nodump.Warning)
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel.options, &tel.metrics, stderr, func(ctx context.Context) int {
		d, err := fs.New(o)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		defer func() { _ = d.Close() }()
		path, h := d.Handler()
		if allowDelete {
			mux := http.NewServeMux()
			mux.Handle(path, h)
			mux.Handle(d.DeleteHandler())
			path, h = "/", mux
		}
		// No default deadline: a large file takes what it takes.
		if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "fs:", err)
			return 1
		}
		return 0
	})
}
