// Command openai, released as atoom-transcribe-openai, is the thin main of the transcribe driver that writes down speech with a
// Whisper model on a server with the OpenAI shape: it serves the port on a UNIX socket, and does nothing else. The library
// (atoom.id/transcribe/openai) is the driver.
//
//	atoom-transcribe-openai [serve] --socket PATH --address URL --model NAME --engine-version V --service NAME --reach machine|network|hosted
//	                        [--language CODE] [--region NAME]... [--token-file FILE] [limits and engine flags]
//	                        [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	                        [--allow-memory-read-by-same-user]
//	                        [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	atoom-transcribe-openai version  (also --version)
//
// The flags, the limits and their defaults are in the driver's README. The socket is guarded (atoom.id/socket,
// docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0 on success, 1 on a failure and 2 on
// a usage error.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
//
// Started by Lambda as the extension atoom-transcribe-openai, it serves with the flags of ATOOM_TRANSCRIBE_OPENAI_ARGS, registers with the
// Extensions API once its socket answers, and stops on SHUTDOWN (socket.LambdaMain, records 0038 and 0085).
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

	"atoom.id/common/nodump"
	"atoom.id/common/place"
	"atoom.id/model"
	client "atoom.id/model/openai"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
	"atoom.id/transcribe/openai"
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
	_, _ = fmt.Fprintln(stderr, "usage: atoom-transcribe-openai serve|version")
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

// telemetry is what the program says about itself to atoom.id/otel, and what its flags say about it.
type telemetry struct {
	options otel.Options
	metrics atoomsocket.Metrics
}

// settings reads the flags of serve into the options of the driver, the path of the socket and the telemetry.
func settings(args []string, accepts *nodump.Options, tel *telemetry, stderr io.Writer) (openai.Options, atoomsocket.Config, error) {
	fs := flag.NewFlagSet("atoom-transcribe-openai serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	accepts.Register(fs)
	tel.metrics.Register(fs)
	tel.options.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	var o openai.Options
	c := &o.Client
	fs.StringVar(&c.Address, "address", "", "the server: http://host:port, https://... or unix:/path (required)")
	fs.BoolVar(&c.AllowPlainHTTP, "allow-plain-http", false, "speak http without TLS to an address that is not loopback")
	fs.StringVar(&c.Model, "model", "", "the model the server is asked for (required)")
	fs.StringVar(&c.ModelVersion, "model-version", "", "the version or digest of the model")
	fs.StringVar(&c.EngineName, "engine-name", client.DefaultEngineName, "the serving program")
	fs.StringVar(&c.EngineVersion, "engine-version", "", "the version of the serving program (required)")
	fs.StringVar(&c.Service, "service", "", "where the model runs, as every answer says (required)")
	reach := fs.String("reach", "", "how far the recording travels: machine, network or hosted (required)")
	fs.Func("region", "a region where a hosted service may process the recording (repeatable)", func(s string) error {
		c.Regions = append(c.Regions, s)
		return nil
	})
	fs.StringVar(&c.TokenFile, "token-file", "", "the file of the bearer token, read at each call")
	fs.Float64Var(&c.Temperature, "temperature", 0, "the temperature of the sampling, 0 to 2")

	fs.StringVar(&o.Language, "language", openai.LanguageAuto, "sent when the host names no one language: auto (whisper.cpp), a code, or empty to send none")
	fs.StringVar(&o.LanguageConfidence, "language-confidence", openai.ConfidenceShort, "when the server is asked how sure it is of a language it guessed: never, short (under 30 s) or guessed (always)")
	fs.Uint64Var(&o.InputBytes, "input-bytes", openai.DefaultInputBytes, "the largest file")
	fs.Uint64Var(&o.DurationMs, "duration-ms", openai.DefaultDurationMs, "the part of a recording that is kept")
	fs.Uint64Var(&o.MaxDurationMs, "max-duration-ms", 0, "the longest recording that is sent, as its WAV, FLAC or Ogg header says; 0 is 2 hours, or --duration-ms when that is more")
	fs.Uint64Var(&o.TextBytes, "text-bytes", openai.DefaultTextBytes, "the text that is kept; more is cut and marked")
	fs.DurationVar(&o.Wall, "wall", openai.DefaultWall, "the longest one recording may take")
	concurrency := fs.Uint("concurrency", 1, "recordings at once")

	if err := fs.Parse(args); err != nil {
		return o, atoomsocket.Config{}, err
	}
	switch {
	case *socket == "" || c.Address == "" || fs.NArg() != 0:
		return o, atoomsocket.Config{}, fmt.Errorf("--socket and --address are required, and there are no arguments")
	case *concurrency > 1024 || o.Wall <= 0:
		return o, atoomsocket.Config{}, fmt.Errorf("a limit is out of bounds")
	}
	if *reach != "" {
		c.Reach = map[string]model.Reach{"machine": model.ReachMachine, "network": model.ReachNetwork, "hosted": model.ReachHosted}[*reach]
	}
	o.Concurrency = uint32(*concurrency)
	cfg, err := guard.Config(*socket)
	return o, cfg, err
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	accepts := nodump.Options{Place: place.Here()}
	tel := telemetry{options: otel.Options{
		Service: "atoom-transcribe-openai",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{transcribev1alpha1connect.TranscribeServiceName}},
	}}
	o, cfg, err := settings(args, &accepts, &tel, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "atoom-transcribe-openai serve:", err)
		return 2
	}
	// No core dump holds a file, and no other process of this user reads this one's memory or open files.
	missing, err := nodump.ProcessWith(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if missing {
		_, _ = fmt.Fprintln(stderr, "atoom-transcribe-openai:", nodump.Warning)
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel.options, &tel.metrics, stderr, func(ctx context.Context) int {
		d, err := openai.New(o)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		path, h := d.Handler()
		if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "atoom-transcribe-openai:", err)
			return 1
		}
		return 0
	})
}
