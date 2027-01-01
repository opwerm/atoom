package start_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"atoom.id/common/harden"
	"atoom.id/common/start"
)

// A whole main of a program with one public listener and one for its health answers. The example is compiled and not run.
func Example() {
	if err := run("127.0.0.1:8080", "127.0.0.1:8081"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(listenAt, healthAt string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // a second signal ends the program

	if _, err := harden.Process(); err != nil { // a program that holds keys
		return err
	}
	// read files, open keys
	start.MemoryLimit(nil)

	wait := start.Wait{Max: 2 * time.Minute}
	if err := wait.Do(ctx, "the database", connectDatabase, start.Temporary); err != nil {
		if ctx.Err() != nil {
			return nil // told to stop during the start
		}
		return err
	}

	// Every listener is bound before one is served.
	public, err := net.Listen("tcp", listenAt)
	if err != nil {
		return err
	}
	health, err := net.Listen("tcp", healthAt)
	if err != nil {
		return err
	}
	checks := http.NewServeMux()
	checks.Handle("/live", start.Live())
	checks.Handle("/ready", start.Ready(connectDatabase, nil))

	err = start.Run(ctx, 10*time.Second,
		start.HTTP("public", public, &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: 10 * time.Second}),
		start.HTTP("health", health, &http.Server{Handler: checks, ReadHeaderTimeout: 10 * time.Second}))
	if errors.Is(err, start.ErrStopUnfinished) {
		slog.Default().Warn("stopped with work still open", "error", err.Error())
		return nil // exit code 0: a restart with one slow request open is no failure
	}
	return err
}

// connectDatabase stands for the program's own: it returns nil once the database answers.
func connectDatabase(context.Context) error { return nil }
