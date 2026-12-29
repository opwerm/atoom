// Command memory serves the Go memory driver of the item port on a UNIX socket, for the conformance kit. It is not released: the program
// atoom-store-memory is the Rust one, with the same flags, and a Go host links the library.
//
//	memory serve --socket PATH [--sweep-interval DURATION] [--changelog-retention DURATION] [--allow-restore]
//	             [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	             [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//
// The exit status is 0 on success, 1 on a failure, 2 on a usage error.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"atoom.id/otel"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "serve" {
		_, _ = fmt.Fprintln(stderr, "usage: memory serve --socket PATH")
		return 2
	}
	fs := flag.NewFlagSet("memory serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard socket.Flags
	guard.Register(fs)
	var o memory.Options
	path := fs.String("socket", "", "the UNIX socket to serve on (required)")
	fs.DurationVar(&o.SweepInterval, "sweep-interval", memory.DefaultSweepInterval, "how often expired items are freed and the change log is trimmed")
	fs.DurationVar(&o.Retention, "changelog-retention", memory.DefaultRetention, "how long the change log keeps a row, at most 168h")
	fs.BoolVar(&o.AllowRestore, "allow-restore", false, "serve Restore")
	tel := otel.Options{
		Service: "atoom-store-memory",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{storev1alpha1connect.ItemServiceName}},
	}
	var metrics socket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *path == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "memory serve: --socket is required")
		return 2
	}
	cfg, err := guard.Config(*path)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "memory serve:", err)
		return 2
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		s, err := memory.New(o)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "memory serve:", err)
			return 2
		}
		go s.RunSweeper(ctx)
		at, h := s.Handler()
		if err := socket.Serve(ctx, cfg, at, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "memory:", err)
			return 1
		}
		return 0
	})
}
