// Command memory serves the Go memory driver of the item port on a UNIX socket, for the conformance kit. It is not released: the program
// atoom-store-memory is the Rust one, with the same flags, and a Go host links the library.
//
//	memory serve --socket PATH [--sweep-interval DURATION] [--changelog-retention DURATION] [--allow-restore]
//	             [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//
// The exit status is 0 on success, 1 on a failure, 2 on a usage error.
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
	"atoom.id/store/memory"
)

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
}
