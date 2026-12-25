// Command kmsserver runs the in-memory KMS fake of the driver's tests (internal/kmsfake) on a loopback port, for the conformance run of
// the key port against atoom-aws (tools/scripts/conformance-key.sh). It is a test program, not a driver, and it is not released.
//
//	kmsserver --url-file PATH
//
// It writes the URL it serves on to --url-file once it is ready, and serves until SIGINT or SIGTERM.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"atoom.id/key/awskms/internal/kmsfake"
)

func main() {
	urlFile := flag.String("url-file", "", "where to write the URL served on (required)")
	flag.Parse()
	if *urlFile == "" {
		_, _ = fmt.Fprintln(os.Stderr, "kmsserver: --url-file is required")
		os.Exit(2)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "kmsserver:", err)
		os.Exit(1)
	}
	srv := &http.Server{Handler: kmsfake.New(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintln(os.Stderr, "kmsserver:", err)
			os.Exit(1)
		}
	}()
	if err := os.WriteFile(*urlFile, []byte("http://"+ln.Addr().String()+"\n"), 0o600); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "kmsserver:", err)
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	<-ctx.Done()
	_ = srv.Close()
}
