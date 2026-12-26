// Command plain serves the test driver of the ask port (package plain) on a UNIX socket, with the kit's configuration for its own
// uid and the kit's control calls beside the port, for the kit's run through a socket. It is for tests only, and no release holds it:
// whoever can call it can answer its questions.
//
//	plain serve --socket PATH [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"atoom.id/ask"
	"atoom.id/ask/conformance"
	"atoom.id/ask/conformance/plain"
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
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(code int, err any) int {
		_, _ = fmt.Fprintln(stderr, "plain serve:", err)
		return code
	}
	if *path == "" || fs.NArg() != 0 {
		return fail(2, "--socket is required, and there are no arguments")
	}
	cfg, err := f.Config(*path)
	if err != nil {
		return fail(2, err)
	}
	d := &plain.Driver{}
	s, err := ask.New(ask.Options{
		Config: conformance.Config(conformance.PlainSetup("uid:" + strconv.Itoa(os.Getuid()))), Driver: d, Build: "plain",
	})
	if err != nil {
		return fail(2, err)
	}
	d.Service = s
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Run(ctx)
	}()
	mux := http.NewServeMux()
	mux.Handle(s.Handler())
	mux.Handle("/kit/", conformance.Control(d))
	err = socket.Serve(ctx, cfg, "/", mux)
	stop()
	<-done
	if err != nil {
		return fail(1, err)
	}
	return 0
}
