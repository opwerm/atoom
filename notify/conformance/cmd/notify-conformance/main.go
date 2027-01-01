// Command notify-conformance runs the conformance kit of the notify port against the test driver that listens on a UNIX socket, or
// another driver started the same way: with the kit's configuration for this process's uid, and the kit's control calls beside the
// port. A driver of a real provider runs the kit in its own tests, over a provider written there.
//
//	notify-conformance --socket PATH [--call-timeout D]
//
// It prints one line for each case. A SKIP line is not a pass. It exits 0 when no case failed, 1 when one failed, and 2 on a usage
// error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"

	"atoom.id/common/codec"
	"atoom.id/notify/conformance"
	"atoom.id/notify/gen/atoom/notify/v1alpha1/notifyv1alpha1connect"
	"atoom.id/socket"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notify-conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("socket", "", "the UNIX socket of the driver")
	timeout := fs.Duration("call-timeout", 0, "the deadline of one call; 0 is 1m")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *path == "" {
		_, _ = fmt.Fprintln(stderr, "usage: notify-conformance --socket PATH [--call-timeout D]")
		return 2
	}
	if err := codec.CheckNoEcho(ctx, socket.Client(*path), "http://notify", notifyv1alpha1connect.NotifyServiceSendProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "notify-conformance: a_malformed_request_is_not_echoed:", err)
		return 1
	}
	if err := codec.CheckUnknownName(ctx, socket.Client(*path), "http://notify", notifyv1alpha1connect.NotifyServiceSendProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "notify-conformance: an_unknown_name_is_refused:", err)
		return 1
	}
	code := 0
	for _, r := range conformance.Run(ctx, conformance.Dial(*path), conformance.Options{
		Setup: conformance.MailSetup("uid:" + strconv.Itoa(os.Getuid())), Sink: conformance.SocketSink(*path), CallTimeout: *timeout,
	}) {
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
