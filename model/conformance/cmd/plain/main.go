// Command plain serves the kit's test driver (package plain) on a UNIX socket, for the conformance run through a socket. It is for
// tests only and no release holds it.
//
//	plain --socket PATH --address http://127.0.0.1:PORT [--reach machine|network|hosted] [--region NAME]...
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"atoom.id/model"
	"atoom.id/model/conformance/plain"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/socket"
)

func main() {
	path := flag.String("socket", "", "the UNIX socket to serve on (required)")
	address := flag.String("address", "", "the base address of the stand-in (required)")
	reach := flag.String("reach", "machine", "machine, network or hosted")
	var regions []string
	flag.Func("region", "a region (repeatable)", func(s string) error { regions = append(regions, s); return nil })
	flag.Parse()
	r, ok := modelv1alpha1.Reach_value["REACH_"+strings.ToUpper(*reach)]
	if *path == "" || *address == "" || !ok {
		_, _ = fmt.Fprintln(os.Stderr, "usage: plain --socket PATH --address URL [--reach R] [--region NAME]...")
		os.Exit(2)
	}
	d, err := plain.New(plain.Options{Address: *address, Reach: modelv1alpha1.Reach(r), Regions: regions})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "plain:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p, h := model.NewHandler(d, model.Upload{})
	if err := socket.Serve(ctx, socket.Config{Socket: *path}, p, h); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "plain:", err)
		os.Exit(1)
	}
}
