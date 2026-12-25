// Command plain serves the test driver of the describe port (package plain) on a UNIX socket, for the kit's run through a socket.
// It is for tests only, and no release holds it.
//
//	plain serve --socket PATH [--reach machine|network|hosted] [--concurrency N]
//	            [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"atoom.id/describe/conformance/plain"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/socket"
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
	reach := fs.String("reach", "machine", "the reach the driver claims: machine, network or hosted")
	limits := plain.DefaultLimits()
	concurrency := fs.Uint("concurrency", uint(limits.Concurrency), "pictures at once")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(code int, err any) int {
		_, _ = fmt.Fprintln(stderr, "plain serve:", err)
		return code
	}
	claimed, known := describev1alpha1.Reach_value["REACH_"+strings.ToUpper(*reach)]
	if *path == "" || fs.NArg() != 0 || *concurrency > 1024 || !known {
		return fail(2, "--socket is required, --reach is machine, network or hosted, and there are no arguments")
	}
	limits.Concurrency = uint32(*concurrency)
	cfg, err := f.Config(*path)
	if err != nil {
		return fail(2, err)
	}
	d, err := plain.New(limits, describev1alpha1.Reach(claimed))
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
