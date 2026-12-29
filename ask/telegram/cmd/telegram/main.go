// Command telegram is the thin main of the Telegram bot driver of the ask port: it serves the port on a UNIX socket and does nothing
// else of its own. The library (atoom.id/ask/telegram) is the driver.
//
//	telegram [serve] --config FILE --socket PATH [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	                 [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	telegram version  (also --version)
//
// The configuration file is one JSON object with two members, "ask" (the port's configuration) and "telegram" (the bot); it holds no
// secret, only the path of the file that does. The README has an example. The socket is guarded (atoom.id/socket,
// docs/socket-guard.md). The exit status is 0 on success, 1 on a failure and 2 on a usage error.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"atoom.id/ask"
	"atoom.id/ask/gen/atoom/ask/v1alpha1/askv1alpha1connect"
	"atoom.id/ask/telegram"
	"atoom.id/otel"
	"atoom.id/sentence"
	atoomsocket "atoom.id/socket"
	"atoom.id/telegram/bot"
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
	_, _ = fmt.Fprintln(stderr, "usage: telegram serve|version")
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
	Port     ask.Config        `json:"ask"`
	Telegram telegram.Settings `json:"telegram"`
}

func load(path string) (file, error) {
	var c file
	f, err := os.Open(path) //nolint:gosec // the configuration the operator names
	if err != nil {
		return c, err
	}
	defer func() { _ = f.Close() }()
	return c, sentence.ReadConfig(f, &c)
}

// whoami asks the Bot API once whether the token is taken; a Bot API that cannot be reached does not stop the start.
func whoami(ctx context.Context, client *bot.Client) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := client.GetMe(ctx); err != nil {
		slog.Warn("ask: the bot cannot be asked who it is", "error", err.Error())
	}
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("telegram serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	config := fs.String("config", "", "the configuration file (required)")
	tel := otel.Options{
		Service: "atoom-ask-telegram",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{askv1alpha1connect.AskServiceName}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	fail := func(code int, err any) int {
		_, _ = fmt.Fprintln(stderr, "telegram serve:", err)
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
	c, err := load(*config)
	if err != nil {
		return fail(1, err)
	}
	client, err := c.Telegram.Client()
	if err != nil {
		return fail(1, err)
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		driver, err := telegram.New(client, telegram.Options{Lines: c.Telegram.Lines, DefaultLocale: c.Port.DefaultLocale})
		if err != nil {
			return fail(1, err)
		}
		s, err := ask.New(ask.Options{Config: c.Port, Driver: driver, Build: "telegram/" + versionString()})
		if err != nil {
			return fail(1, err)
		}
		id, err := client.ID()
		if err != nil {
			return fail(1, err)
		}
		// The same id in the start line of the notices and in this one is one shared bot.
		slog.Info("ask: starting", "bot_id", id, "version", versionString())
		whoami(ctx, client)
		if id == c.Telegram.NoticesBotID {
			slog.Warn("ask: one bot for notices and questions: a leaked token of the notices reaches the questions; use two bots")
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = driver.Run(ctx, s.Answer)
		}()
		go func() {
			defer wg.Done()
			_ = s.Run(ctx)
		}()
		path, h := s.Handler()
		err = atoomsocket.Serve(ctx, cfg, path, h)
		cancel()
		wg.Wait()
		if err != nil {
			return fail(1, err)
		}
		return 0
	})
}
