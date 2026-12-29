// Command mail is the thin main of the mail driver of the notify port: it serves the port on a UNIX socket, keeps the timers of the
// expected templates and the heartbeat, and does nothing else. The library (atoom.id/notify/mail) is the driver.
//
//	mail [serve] --config FILE --socket PATH [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	             [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	mail version  (also --version)
//
// The configuration file is one JSON object with two members, "notify" (the templates, destinations, classes, limits and timers) and
// "mail" (the server and the sender); it holds no secret, only the paths of the files that do. The README has an example. The socket
// is guarded (atoom.id/socket, docs/socket-guard.md): mode 0600 and the uid of the process by default, and a caller is named
// "uid:<number>" in the configuration. The exit status is 0 on success, 1 on a failure and 2 on a usage error.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"atoom.id/notify"
	"atoom.id/notify/gen/atoom/notify/v1alpha1/notifyv1alpha1connect"
	"atoom.id/notify/mail"
	"atoom.id/otel"
	"atoom.id/sentence"
	atoomsocket "atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	os.Exit(atoomsocket.LambdaMain(os.Args, []string{"serve"}, os.Stderr, func(args []string) int {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return run(ctx, args, os.Stdout, os.Stderr)
	}))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch {
	case verb == "version" || verb == "--version":
		_, _ = fmt.Fprintln(stdout, versionString())
		return 0
	case verb == "serve":
		return serve(ctx, args[1:], stderr)
	case strings.HasPrefix(verb, "-"):
		// A container names flags alone.
		return serve(ctx, args, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: mail serve|version")
	return 2
}

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

// file is the configuration file.
type file struct {
	Notify notify.Config `json:"notify"`
	Mail   mail.Settings `json:"mail"`
}

// load reads the configuration and makes the service.
func load(path string) (*notify.Service, error) {
	f, err := os.Open(path) //nolint:gosec // the configuration the operator names
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var c file
	if err := sentence.ReadConfig(f, &c); err != nil {
		return nil, err
	}
	d, err := mail.New(c.Mail)
	if err != nil {
		return nil, err
	}
	return notify.New(notify.Options{Config: c.Notify, Driver: d, Build: "mail/" + versionString()})
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("mail serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	config := fs.String("config", "", "the configuration file (required)")
	tel := otel.Options{
		Service: "atoom-notify-mail",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{notifyv1alpha1connect.NotifyServiceName}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	fail := func(code int, err any) int {
		_, _ = fmt.Fprintln(stderr, "mail serve:", err)
		return code
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *socket == "" || *config == "" || fs.NArg() != 0 {
		return fail(2, "--config and --socket are required, and there are no arguments")
	}
	cfg, err := guard.Config(*socket)
	if err != nil {
		return fail(2, err)
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		s, err := load(*config)
		if err != nil {
			return fail(1, err)
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = s.Run(ctx)
		}()
		path, h := s.Handler()
		err = atoomsocket.Serve(ctx, cfg, path, h)
		cancel()
		<-done // the state file is written
		if err != nil {
			return fail(1, err)
		}
		return 0
	})
}
