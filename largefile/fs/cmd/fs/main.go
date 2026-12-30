// Command fs is the thin main of the local directory driver of the large file port: it serves it on a UNIX socket, and does nothing
// else. The library (atoom.id/largefile/fs) is the driver.
//
//	fs [serve] --socket PATH --root DIR [--max-file-bytes N] [--upload-idle D] [--upload-max D] [--download-idle D]
//	           [--max-upload-bytes N] [--unfinished-after D]
//	           [--allow-delete][--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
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
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"atoom.id/common/nodump"
	"atoom.id/common/place"
	"atoom.id/largefile"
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

// defaultUnfinishedAfter is when an unfinished upload is given up, when --unfinished-after is not given.
const defaultUnfinishedAfter = 7 * 24 * time.Hour

// telemetry is what the program says about itself to atoom.id/otel, and what its flags say about it.
type telemetry struct {
	options otel.Options
	metrics atoomsocket.Metrics
}

// settings reads the flags of serve into the options of the driver, the configuration of the socket and the telemetry.
func settings(args []string, accepts *nodump.Options, tel *telemetry, allowDelete *bool, sweepAfter *time.Duration, stderr io.Writer) (fs.Options, atoomsocket.Config, error) {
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
	f.Int64Var(&o.MaxFileBytes, "max-file-bytes", 0, "the largest file of one Create; not given, it is 5 GiB")
	f.Int64Var(&o.MaxUploadBytes, "max-upload-bytes", 0, "the largest file of an upload in pieces; not given, it is --max-file-bytes when that is, else 5 TiB")
	f.DurationVar(sweepAfter, "unfinished-after", defaultUnfinishedAfter, "remove an unfinished upload that nothing wrote to or resumed for this long; 0 never does")
	f.DurationVar(&o.Limits.UploadIdle, "upload-idle", 0, "the longest one read of an upload may wait; 0 is 30s")
	f.DurationVar(&o.Limits.UploadMax, "upload-max", 0, "the longest a whole upload may take; 0 is 6h")
	f.DurationVar(&o.Limits.DownloadIdle, "download-idle", 0, "the longest one write of a download may wait; 0 is 2m")
	f.BoolVar(allowDelete, "allow-delete", false, "serve the delete service too: without it nothing can be deleted")
	if err := f.Parse(args); err != nil {
		return o, atoomsocket.Config{}, err
	}
	// A bound that is not given is the driver's; one that is given is above 0.
	bad := false
	f.Visit(func(given *flag.Flag) {
		bad = bad || given.Name == "max-file-bytes" && o.MaxFileBytes <= 0 || given.Name == "max-upload-bytes" && o.MaxUploadBytes <= 0
	})
	switch {
	case *socket == "" || o.Root == "" || f.NArg() != 0:
		return o, atoomsocket.Config{}, errors.New("--socket and --root are required, and there are no arguments")
	case bad:
		return o, atoomsocket.Config{}, errors.New("--max-file-bytes and --max-upload-bytes are positive numbers")
	case *sweepAfter < 0:
		return o, atoomsocket.Config{}, errors.New("--unfinished-after is not negative")
	}
	cfg, err := guard.Config(*socket)
	return o, cfg, err
}

// every is the time from one sweep to the next: a day, or the age at which an upload is given up where that is less.
func every(after time.Duration) time.Duration { return min(after, 24*time.Hour) }

// sweep removes the unfinished uploads that are older than after, at the start and then every [every].
func sweep(ctx context.Context, d *fs.Driver, after time.Duration) {
	t := time.NewTicker(every(after))
	defer t.Stop()
	for {
		if n, err := d.Sweep(ctx, after); err != nil && ctx.Err() == nil {
			slog.Error("sweeping unfinished uploads failed", "cause", largefile.Cause(err))
		} else if n > 0 {
			slog.Info("removed unfinished uploads", "uploads", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	accepts := nodump.Options{Place: place.Here()}
	tel := telemetry{options: otel.Options{
		Service: "atoom-largefile-fs",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{largefilev1alpha1connect.LargeFileServiceName}},
	}}
	var allowDelete bool
	var sweepAfter time.Duration
	o, cfg, err := settings(args, &accepts, &tel, &allowDelete, &sweepAfter, stderr)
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
		if sweepAfter > 0 {
			sctx, stop := context.WithCancel(ctx)
			swept := make(chan struct{})
			go func() {
				defer close(swept)
				sweep(sctx, d, sweepAfter)
			}()
			defer func() { stop(); <-swept }()
		}
		// No default deadline: a large file takes what it takes.
		if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "fs:", err)
			return 1
		}
		return 0
	})
}
