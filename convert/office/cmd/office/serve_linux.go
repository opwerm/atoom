//go:build linux

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"atoom.id/common/nodump"
	"atoom.id/common/place"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/convert/office"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
)

func child(args []string) (int, bool) { return office.RunChild(args) }

func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("office serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	accepts := nodump.Options{Place: place.Here()}
	accepts.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	limits := office.DefaultLimits()
	var opts office.Options
	fs.Uint64Var(&limits.InputBytes, "input-bytes", limits.InputBytes, "the largest file")
	fs.Uint64Var(&limits.TextBytes, "text-bytes", limits.TextBytes, "the text that is kept")
	wall := fs.Duration("wall", time.Duration(limits.WallMs)*time.Millisecond, "the longest one file may take") //nolint:gosec // the default
	fs.DurationVar(&opts.CPUTime, "cpu", office.DefaultCPUTime, "the CPU time of the child of one file, in whole seconds")
	fs.Uint64Var(&limits.MemoryBytes, "memory-bytes", limits.MemoryBytes, "the data memory of the child of one file")
	concurrency := fs.Uint("concurrency", uint(limits.Concurrency), "the files read at once")
	fs.BoolVar(&opts.AllowUnconfined, "allow-unconfined", false, "start on a host that gives neither Landlock nor seccomp")
	fs.StringVar(&opts.Service, "service", office.DefaultService, "where the engine runs, as every answer says")
	tel := otel.Options{
		Service: "atoom-convert-office",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{convertv1alpha1connect.ConvertServiceName}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	usage := func(msg any) int {
		_, _ = fmt.Fprintln(stderr, "office serve:", msg)
		return 2
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *socket == "" || fs.NArg() != 0 {
		return usage("--socket is required, and there are no arguments")
	}
	if *wall == 0 { // 0 is the default, as not giving the flag
		*wall = time.Duration(limits.WallMs) * time.Millisecond //nolint:gosec // the default
	}
	if *concurrency > 1024 || *wall < time.Millisecond {
		return usage("--concurrency or --wall is out of bounds")
	}
	limits.Concurrency = uint32(*concurrency)
	limits.WallMs = uint64(*wall / time.Millisecond)
	opts.Limits = limits
	cfg, err := guard.Config(*socket)
	if err != nil {
		return usage(err)
	}
	// No core dump holds a file, and no other process of this user reads this one's memory or open files.
	missing, err := nodump.ProcessWith(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "office:", err)
		return 1
	}
	if missing {
		_, _ = fmt.Fprintln(stderr, "office:", nodump.Warning)
	}
	opts.AllowReadableChild = missing
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		d, err := office.New(ctx, opts)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		path, h := d.Handler()
		if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "office:", err)
			return 1
		}
		return 0
	})
}
