// Command plain serves the test driver of the notify port (package plain) on a UNIX socket, with the kit's configuration for its own
// uid and the kit's control calls beside the port, for the kit's run through a socket. It is for tests only, and no release holds it.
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

	"atoom.id/notify"
	"atoom.id/notify/conformance"
	"atoom.id/notify/conformance/plain"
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
	s, err := notify.New(notify.Options{
		Config: conformance.Config(conformance.MailSetup("uid:" + strconv.Itoa(os.Getuid()))), Driver: d, Build: "plain",
	})
	if err != nil {
		return fail(2, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mux := http.NewServeMux()
	mux.Handle(s.Handler())
	mux.Handle("/kit/", conformance.Control(d))
	if err := socket.Serve(ctx, cfg, "/", mux); err != nil {
		return fail(1, err)
	}
	return 0
}
