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
	"atoom.id/convert/pdf"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
)

func child(args []string) (int, bool) { return pdf.RunChild(args) }

func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("pdf serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	accepts := nodump.Options{Place: place.Here()}
	accepts.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	limits := pdf.DefaultLimits()
	var opts pdf.Options
	fs.Uint64Var(&limits.InputBytes, "input-bytes", limits.InputBytes, "the largest file")
	pages := fs.Uint("pages", uint(limits.Pages), "the pages that are read; 0 is all")
	fs.Uint64Var(&limits.TextBytes, "text-bytes", limits.TextBytes, "the text that is kept")
	fs.Uint64Var(&opts.OutputBytes, "output-bytes", 0, "the most that is read from a child; 0 is 1 MiB, or twice --text-bytes")
	wall := fs.Duration("wall", time.Duration(limits.WallMs)*time.Millisecond, "the longest one file may take") //nolint:gosec // the default
	fs.DurationVar(&opts.CPUTime, "cpu", pdf.DefaultCPUTime, "the CPU time of the child of one file, in whole seconds")
	fs.Uint64Var(&limits.MemoryBytes, "memory-bytes", limits.MemoryBytes, "the data memory of the child of one file")
	concurrency := fs.Uint("concurrency", uint(limits.Concurrency), "the files read at once")
	drawPages := fs.Uint("draw-pages", pdf.DefaultDrawPages, "the most pages of one call of Draw")
	fs.Uint64Var(&opts.DrawBytes, "draw-bytes", pdf.DefaultDrawBytes, "the most bytes of pictures of one answer of Draw, at least 17 MiB")
	fs.DurationVar(&opts.DrawWall, "draw-wall", pdf.DefaultDrawWall, "the longest one call of Draw may take, with as much CPU time")
	side := fs.Uint("max-side", uint(pdf.DefaultMaxSide), "the longest side of a picture, in pixels")
	fs.StringVar(&opts.Scratch, "scratch", "", "where the compiled PDFium is kept; empty is the temporary directory")
	fs.BoolVar(&opts.AllowUnconfined, "allow-unconfined", false, "start on a host that gives neither Landlock nor seccomp")
	fs.StringVar(&opts.Service, "service", pdf.DefaultService, "where the engine runs, as every answer says")
	tel := otel.Options{
		Service: "atoom-convert-pdf",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{convertv1alpha1connect.ConvertServiceName}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	usage := func(msg any) int {
		_, _ = fmt.Fprintln(stderr, "pdf serve:", msg)
		return 2
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *socket == "" || fs.NArg() != 0 {
		return usage("--socket is required, and there are no arguments")
	}
	// 0 is the default, as not giving the flag.
	if *wall == 0 {
		*wall = time.Duration(limits.WallMs) * time.Millisecond //nolint:gosec // the default
	}
	if opts.DrawWall == 0 {
		opts.DrawWall = pdf.DefaultDrawWall
	}
	if *pages > 1<<24 || *concurrency > 1024 || *wall < time.Millisecond {
		return usage("--pages, --concurrency or --wall is out of bounds")
	}
	if *drawPages < 1 || *drawPages > 256 || *side < 1 || *side > 4096 || opts.DrawBytes == 0 || opts.DrawWall < time.Second {
		return usage("--draw-pages, --draw-bytes, --draw-wall or --max-side is out of bounds")
	}
	opts.DrawPages, opts.MaxSide = uint32(*drawPages), uint32(*side)
	limits.Pages, limits.Concurrency = uint32(*pages), uint32(*concurrency)
	limits.WallMs = uint64(*wall / time.Millisecond)
	opts.Limits = limits
	cfg, err := guard.Config(*socket)
	if err != nil {
		return usage(err)
	}
	// No core dump holds a file, and no other process of this user reads this one's memory or open files.
	missing, err := nodump.ProcessWith(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "pdf:", err)
		return 1
	}
	if missing {
		_, _ = fmt.Fprintln(stderr, "pdf:", nodump.Warning)
	}
	opts.AllowReadableChild = missing
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		d, err := pdf.New(ctx, opts)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		defer func() { _ = d.Close() }()
		path, h := d.Handler()
		if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "pdf:", err)
			return 1
		}
		return 0
	})
}
