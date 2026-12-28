// Command largefile-conformance runs the conformance kit of the large file port against a driver that listens on a UNIX socket.
//
//	largefile-conformance --socket PATH [--call-timeout D]
//
// It prints one line for each case. It writes files under a new prefix and leaves them there: the port has no delete. It exits 0
// when no case failed, 1 when one failed, and 2 on a usage error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"atoom.id/common/codec"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	"atoom.id/socket"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("largefile-conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("socket", "", "the UNIX socket of the driver")
	timeout := fs.Duration("call-timeout", 0, "the deadline of one case; 0 is 2m")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *path == "" {
		_, _ = fmt.Fprintln(stderr, "usage: largefile-conformance --socket PATH [--call-timeout D]")
		return 2
	}
	if err := codec.CheckNoEcho(ctx, socket.Client(*path), "http://largefile", largefilev1alpha1connect.LargeFileServiceStatProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "largefile-conformance: a_malformed_request_is_not_echoed:", err)
		return 1
	}
	code := 0
	for _, r := range conformance.Run(ctx, conformance.Dial(*path), conformance.Options{CallTimeout: *timeout}) {
		if r.Err != nil {
			code = 1
			_, _ = fmt.Fprintf(stdout, "FAIL %s: %v\n", r.Name, r.Err)
			continue
		}
		_, _ = fmt.Fprintf(stdout, "PASS %s\n", r.Name)
	}
	return code
}
