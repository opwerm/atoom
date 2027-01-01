// Command search-conformance runs the conformance kit of the search port against a driver that listens on UNIX sockets.
//
//	search-conformance --socket PATH [--read-socket PATH] [--seed N] [--queries N]
//	search-conformance --print-declaration
//
// The driver under test is started under the declaration that --print-declaration writes. --socket is its write side and --read-socket its
// read side (the same socket when left out). It prints one line for each case. The random case prints its seed: --seed repeats it. It exits 0
// when every case passed, 1 when one failed or did not run, and 2 on a usage error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"atoom.id/common/codec"
	"atoom.id/search/conformance"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/socket"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("search-conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	write := fs.String("socket", "", "the UNIX socket of the driver's write side")
	read := fs.String("read-socket", "", "the UNIX socket of its read side; the same socket when left out")
	seed := fs.Int64("seed", 0, "the seed of the random case; 0 draws one")
	queries := fs.Int("queries", 0, "how many random queries are asked; 0 is 600")
	declaration := fs.Bool("print-declaration", false, "write the declaration the driver must be started under, as JSON, and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || (*write == "") == !*declaration {
		_, _ = fmt.Fprintln(stderr, "usage: search-conformance --socket PATH [--read-socket PATH] [--seed N] [--queries N] | --print-declaration")
		return 2
	}
	if *declaration {
		_, _ = stdout.Write(conformance.Declaration())
		return 0
	}
	if *read == "" {
		*read = *write
	}
	for _, side := range []struct{ path, procedure string }{
		{*write, searchv1alpha1connect.SearchWriteServiceGetCursorProcedure},
		{*read, searchv1alpha1connect.SearchReadServiceSearchProcedure},
	} {
		if err := codec.CheckNoEcho(ctx, socket.Client(side.path), "http://search", side.procedure); err != nil {
			_, _ = fmt.Fprintln(stderr, "search-conformance: a_malformed_request_is_not_echoed:", err)
			return 1
		}
		if err := codec.CheckUnknownName(ctx, socket.Client(side.path), "http://search", side.procedure); err != nil {
			_, _ = fmt.Fprintln(stderr, "search-conformance: an_unknown_name_is_refused:", err)
			return 1
		}
	}
	code := 0
	for _, r := range conformance.Run(ctx, conformance.Dial(*write, *read), conformance.Options{Seed: *seed, Queries: *queries}) {
		note := ""
		if r.Note != "" {
			note = " (" + r.Note + ")"
		}
		switch {
		case r.Err != nil:
			code = 1
			_, _ = fmt.Fprintf(stdout, "FAIL %s%s: %v\n", r.Name, note, r.Err)
		case r.Skipped != "":
			code = 1
			_, _ = fmt.Fprintf(stdout, "SKIP %s: %s\n", r.Name, r.Skipped)
		default:
			_, _ = fmt.Fprintf(stdout, "PASS %s%s\n", r.Name, note)
		}
	}
	return code
}
