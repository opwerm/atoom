// Command example is a small program made of atoom's parts, for the test of the installation shapes (tools/shapes): it keeps
// notes sealed, signs and checks tokens, and counts up to a ceiling. The same executable runs on one machine, on several boards, in a
// container and as an AWS Lambda function; the drivers that it binds are configuration. It is not released.
//
//	example serve --config FILE
//	example purposes            # the declaration that a key driver behind a socket is started with
//
// Started by Lambda as a function it has no argument and takes them from EXAMPLE_ARGS, a JSON array (record 0085).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"atoom.id/blocks/seal"
	"atoom.id/common/harden"
	"atoom.id/common/place"
)

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "example:", err)
		os.Exit(1)
	}
}

func run() error {
	here := place.Here()
	args, err := place.Args(os.Args, "EXAMPLE_ARGS")
	if err != nil {
		return err
	}
	switch {
	case len(args) == 1 && args[0] == "purposes":
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"purposes": seal.KeyPurposes("", sealPurposes)})
	case len(args) != 3 || args[0] != "serve" || args[1] != "--config":
		return errors.New("usage: example serve --config FILE")
	}
	text, err := os.ReadFile(args[2]) //nolint:gosec // the configuration that the operator names
	if err != nil {
		return err
	}
	var c config
	if err := json.Unmarshal(text, &c); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The seal block opens data keys in this process, wherever its key driver runs: the steps come first (record 0049).
	harden.OnSwapLoss(func(error) { stop() })
	report, err := harden.ProcessWith(harden.Options{Place: here, AllowMemoryReadBySameUser: c.AllowMemoryReadBySameUser})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(os.Stderr, "example: %s: %s\n", here, report)
	a, closeAll, err := open(ctx, c)
	if err != nil {
		return err
	}
	defer closeAll()

	if here == place.LambdaFunction {
		return function(ctx, os.Getenv(place.RuntimeAPIEnv), a)
	}
	server := &http.Server{Addr: c.Listen, Handler: a, ReadHeaderTimeout: 10 * time.Second}
	ended := make(chan error, 1)
	go func() { ended <- server.ListenAndServe() }()
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if server.Shutdown(shutdown) != nil {
		_ = server.Close() // Go counts a connection that a client opened and never used as busy for as long as this
	}
	return nil
}
