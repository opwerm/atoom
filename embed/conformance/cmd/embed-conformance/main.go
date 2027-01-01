// Command embed-conformance runs the conformance kit of the embed port against a driver that listens on a UNIX socket.
//
//	embed-conformance --socket PATH [--failed-check] [--failed-picture-check] [--busy-wait D] [--call-timeout D]
//
// It prints one line for each case. A SKIP line is a case that does not apply to the driver as it was started (the reach needs a
// driver beyond the machine); it is not a pass. It exits 0 when no case failed, 1 when one failed, and 2 on a usage error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"atoom.id/common/codec"
	"atoom.id/embed/conformance"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/socket"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("embed-conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("socket", "", "the UNIX socket of the driver")
	failed := fs.Bool("failed-check", false, "the driver was started with a space check that fails")
	failedPictures := fs.Bool("failed-picture-check", false, "the driver was started with a picture check that fails")
	busy := fs.Duration("busy-wait", 0, "how long a good call is tried again while the driver says busy; 0 is 10s")
	timeout := fs.Duration("call-timeout", 0, "the deadline of one call; 0 is 2m")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *path == "" {
		_, _ = fmt.Fprintln(stderr, "usage: embed-conformance --socket PATH [--failed-check] [--failed-picture-check] [--busy-wait D] [--call-timeout D]")
		return 2
	}
	if err := codec.CheckNoEcho(ctx, socket.Client(*path), "http://embed", embedv1alpha1connect.EmbedServiceEmbedProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "embed-conformance: a_malformed_request_is_not_echoed:", err)
		return 1
	}
	if err := codec.CheckUnknownName(ctx, socket.Client(*path), "http://embed", embedv1alpha1connect.EmbedServiceEmbedProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "embed-conformance: an_unknown_name_is_refused:", err)
		return 1
	}
	code := 0
	o := conformance.Options{BusyWait: *busy, CallTimeout: *timeout, FailedCheck: *failed, FailedPictureCheck: *failedPictures}
	for _, r := range conformance.Run(ctx, conformance.Dial(*path), o) {
		switch {
		case r.Err != nil:
			code = 1
			_, _ = fmt.Fprintf(stdout, "FAIL %s: %v\n", r.Name, r.Err)
		case r.Skipped != "":
			_, _ = fmt.Fprintf(stdout, "SKIP %s: %s\n", r.Name, r.Skipped)
		default:
			_, _ = fmt.Fprintf(stdout, "PASS %s\n", r.Name)
		}
	}
	return code
}
