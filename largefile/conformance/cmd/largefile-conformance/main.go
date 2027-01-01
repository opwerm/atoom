// Command largefile-conformance runs the conformance kit of the large file port against a driver that listens on a UNIX socket.
//
//	largefile-conformance --socket PATH [--delete] [--call-timeout D]
//
// It prints one line for each case. Without --delete it holds the driver to refusing every delete; with it, to the delete service.
// It cannot lock a file, so the case of a lock is skipped here. It writes files under a new prefix and leaves them there. It exits 0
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
	deletes := fs.Bool("delete", false, "the driver serves the delete service")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *path == "" {
		_, _ = fmt.Fprintln(stderr, "usage: largefile-conformance --socket PATH [--delete] [--call-timeout D]")
		return 2
	}
	procedures := []string{largefilev1alpha1connect.LargeFileServiceStatProcedure}
	if *deletes {
		procedures = append(procedures, largefilev1alpha1connect.LargeFileDeleteServiceDeleteProcedure)
	}
	for _, p := range procedures {
		if err := codec.CheckNoEcho(ctx, socket.Client(*path), "http://largefile", p); err != nil {
			_, _ = fmt.Fprintln(stderr, "largefile-conformance: a_malformed_request_is_not_echoed:", err)
			return 1
		}
		if err := codec.CheckUnknownName(ctx, socket.Client(*path), "http://largefile", p); err != nil {
			_, _ = fmt.Fprintln(stderr, "largefile-conformance: an_unknown_name_is_refused:", err)
			return 1
		}
	}
	o := conformance.Options{CallTimeout: *timeout, Delete: conformance.DialDelete(*path), Deletes: *deletes}
	code := 0
	for _, r := range conformance.Run(ctx, conformance.Dial(*path), o) {
		if r.Skipped != "" && r.Err == nil {
			_, _ = fmt.Fprintf(stdout, "SKIP %s: %s\n", r.Name, r.Skipped)
			continue
		}
		if r.Err != nil {
			code = 1
			_, _ = fmt.Fprintf(stdout, "FAIL %s: %v\n", r.Name, r.Err)
			continue
		}
		_, _ = fmt.Fprintf(stdout, "PASS %s\n", r.Name)
	}
	return code
}
