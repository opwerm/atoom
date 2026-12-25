// Command plain serves the test driver of the transcribe port (package plain) on a UNIX socket, for the kit's run through a socket.
// It is for tests only, and no release holds it.
//
//	plain serve --socket PATH [--input-bytes N] [--duration-ms N] [--text-bytes N] [--concurrency N]
//	            [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"atoom.id/socket"
	"atoom.id/transcribe/conformance/plain"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "serve" {
		_, _ = fmt.Fprintln(stderr, "usage: plain serve --socket PATH")
		return 2
	}
	fs := flag.NewFlagSet("plain serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f socket.Flags
	f.Register(fs)
	path := fs.String("socket", "", "the UNIX socket to serve on (required)")
	limits := plain.DefaultLimits()
	fs.Uint64Var(&limits.InputBytes, "input-bytes", limits.InputBytes, "the largest recording")
	fs.Uint64Var(&limits.DurationMs, "duration-ms", limits.DurationMs, "the part of a recording that is kept; 0 is all")
	fs.Uint64Var(&limits.TextBytes, "text-bytes", limits.TextBytes, "the text that is kept")
	concurrency := fs.Uint("concurrency", uint(limits.Concurrency), "the recordings at once")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(code int, err any) int {
		_, _ = fmt.Fprintln(stderr, "plain serve:", err)
		return code
	}
	if *path == "" || fs.NArg() != 0 || *concurrency > 1024 {
		return fail(2, "--socket is required, --concurrency is bounded, and there are no arguments")
	}
	limits.Concurrency = uint32(*concurrency)
	cfg, err := f.Config(*path)
	if err != nil {
		return fail(2, err)
	}
	d, err := plain.New(limits)
	if err != nil {
		return fail(2, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p, h := d.Handler()
	if err := socket.Serve(ctx, cfg, p, h); err != nil {
		return fail(1, err)
	}
	return 0
}
