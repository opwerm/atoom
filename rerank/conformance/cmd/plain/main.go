// Command plain serves the test driver of the rerank port (package plain) on a UNIX socket, for the kit's run through a socket.
// It is for tests only, and no release holds it.
//
//	plain serve --socket PATH [--reach machine|network|hosted] [--check right|none|wrong] [--delay D]
//	            [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"atoom.id/rerank/conformance/plain"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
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
	check := fs.String("check", "right", "the plain questions of the score check: right, none or wrong")
	delay := fs.Duration("delay", 10*time.Millisecond, "what the pretend server takes for one candidate")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(code int, err any) int {
		_, _ = fmt.Fprintln(stderr, "plain serve:", err)
		return code
	}
	claimed, known := rerankv1alpha1.Reach_value["REACH_"+strings.ToUpper(*reach)]
	if *path == "" || fs.NArg() != 0 || !known || !slices.Contains([]string{"right", "none", "wrong"}, *check) {
		return fail(2, "--socket is required, --reach is machine, network or hosted, --check is right, none or wrong")
	}
	o := plain.Options{Reach: rerankv1alpha1.Reach(claimed), Delay: *delay, Check: *check}
	if *check == "right" {
		o.Check = plain.CheckRight
	}
	cfg, err := f.Config(*path)
	if err != nil {
		return fail(2, err)
	}
	d, err := plain.New(o)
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
