// Command model-conformance runs the conformance kit of the model port against a driver that listens on a UNIX socket. The kit
// brings the service: it serves a stand-in on a loopback address, and the driver must have been started with that address.
//
//	model-conformance --socket PATH --standin 127.0.0.1:PORT [--token-file FILE] [--call-timeout D] [--max-wall D]
//
// It prints one line for each case. A SKIP line is a case that does not apply to the driver as it was started; it is not a pass. It
// exits 0 when no case failed, 1 when one failed, and 2 on a usage error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"atoom.id/common/codec"
	"atoom.id/model/conformance"
	"atoom.id/model/conformance/standin"
	"atoom.id/model/gen/atoom/model/v1alpha1/modelv1alpha1connect"
	"atoom.id/socket"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("model-conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("socket", "", "the UNIX socket of the driver")
	listen := fs.String("standin", "", "the loopback address the stand-in serves on: the driver's service")
	tokenFile := fs.String("token-file", "", "the file of the token the driver was given")
	timeout := fs.Duration("call-timeout", 0, "the deadline of one call; 0 is 2m")
	wall := fs.Duration("max-wall", 0, "the largest wall time of a driver for which a stalled service is tried; 0 is 20s")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *path == "" || *listen == "" {
		_, _ = fmt.Fprintln(stderr, "usage: model-conformance --socket PATH --standin 127.0.0.1:PORT [--token-file FILE]")
		return 2
	}
	var token string
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "model-conformance:", err)
			return 2
		}
		token = strings.TrimSpace(string(b))
	}
	stand := standin.New()
	_, stop, err := stand.Listen(*listen)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "model-conformance:", err)
		return 2
	}
	defer stop()
	if err := codec.CheckNoEcho(ctx, socket.Client(*path), "http://model", modelv1alpha1connect.ModelServiceCapabilitiesProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "model-conformance: a_malformed_request_is_not_echoed:", err)
		return 1
	}
	code := 0
	results := conformance.Run(ctx, conformance.Dial(*path), conformance.Options{Stand: stand, Token: token, CallTimeout: *timeout, MaxWall: *wall})
	for _, r := range results {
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
	for _, m := range stand.Malformed() {
		code = 1
		_, _ = fmt.Fprintln(stdout, "FAIL the stand-in could not read a request:", m)
	}
	return code
}
