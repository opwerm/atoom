// Command openai is the thin main of the embed driver for servers with the OpenAI shape: it serves the port on a UNIX socket, and
// does nothing else. The library (atoom.id/embed/openai) is the driver.
//
//	openai [serve] --socket PATH --address URL --model NAME --engine-version V --service NAME --reach machine|network|hosted
//	              [--card NAME | --card-file FILE] [--region NAME]... [--token-file FILE]
//	              [--pictures llama.cpp --picture-tokens N]
//	              [limits, price and engine flags] [--check-ahead]
//	              [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	              [--allow-memory-read-by-same-user]
//	              [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	openai version  (also --version)
//
// The flags, the limits and their defaults are in the driver's README. The socket is guarded (atoom.id/socket,
// docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0 on success, 1 on a failure and 2 on
// a usage error.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
//
// Started by Lambda as the extension atoom-embed-openai, it serves with the flags of ATOOM_EMBED_OPENAI_ARGS, registers with the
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
	"sync"
	"syscall"
	"time"

	"atoom.id/common/nodump"
	"atoom.id/common/place"
	"atoom.id/embed"
	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
	"atoom.id/embed/openai"
	"atoom.id/model"
	client "atoom.id/model/openai"
	"atoom.id/otel"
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
	_, _ = fmt.Fprintln(stderr, "usage: openai serve|version")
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
func settings(args []string, accepts *nodump.Options, tel *telemetry, ahead *bool, stderr io.Writer) (openai.Options, atoomsocket.Config, error) {
	fs := flag.NewFlagSet("openai serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	accepts.Register(fs)
	tel.metrics.Register(fs)
	tel.options.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	l := embed.DefaultLimits()
	var o openai.Options
	c := &o.Client
	fs.StringVar(&c.Address, "address", "", "the server: http://host:port, https://... or unix:/path (required)")
	fs.BoolVar(&c.AllowPlainHTTP, "allow-plain-http", false, "speak http without TLS to an address that is not loopback")
	fs.StringVar(&c.Model, "model", "", "the model the server is asked for (required)")
	fs.StringVar(&c.ModelVersion, "model-version", "", "the version or digest of the model file")
	fs.StringVar(&c.EngineName, "engine-name", client.DefaultEngineName, "the serving program")
	fs.StringVar(&c.EngineVersion, "engine-version", "", "the version of the serving program (required)")
	fs.StringVar(&c.Service, "service", "", "where the model runs, as every answer says (required)")
	reach := fs.String("reach", "", "how far the texts travel: machine, network or hosted (required)")
	fs.Func("region", "a region where a hosted service may process the texts (repeatable)", func(s string) error {
		c.Regions = append(c.Regions, s)
		return nil
	})
	fs.StringVar(&c.TokenFile, "token-file", "", "the file of the bearer token, read at each call")

	fs.StringVar(&o.Card, "card", "", "the built-in card of the model: "+strings.Join(openai.Cards(), ", ")+" (default "+openai.DefaultCard+")")
	fs.StringVar(&o.CardFile, "card-file", "", "a card that replaces the built-in one")
	batch := fs.Uint("server-batch", client.DefaultBatch, "texts in one request to the server")
	texts := fs.Uint("texts", uint(l.Texts), "texts in one call")
	textBytes := fs.Uint64("text-bytes", l.TextBytes, "bytes of one text")
	textTokens := fs.Uint("text-tokens", 0, "tokens of one text, counted by the server's /tokenize; 0 counts none")
	callBytes := fs.Uint64("call-bytes", l.CallBytes, "bytes of the texts of one call")
	wall := fs.Duration("wall", time.Duration(l.WallMs)*time.Millisecond, "the longest one call may take") //nolint:gosec // the default
	concurrency := fs.Uint("concurrency", uint(l.Concurrency), "calls with documents at once")
	questions := fs.Uint("question-concurrency", uint(l.QuestionConcurrency), "calls with questions at once")
	fs.DurationVar(&o.CheckEvery, "check-every", embed.DefaultCheckEvery, "how long a passed check of the space is good")
	fs.BoolVar(ahead, "check-ahead", false, "renew a passed space check before it runs out, also while nobody calls")
	fs.StringVar(&o.Pictures, "pictures", "", "take pictures too: the server's form of them, "+openai.PicturesLlamaCpp+"; empty takes none")
	pictureTokens := fs.Uint("picture-tokens", 0, "the tokens the server gives a picture, as it was started (required with --pictures)")
	pictureBytes := fs.Uint64("picture-bytes", embed.DefaultPictureBytes, "bytes of one picture")
	picturePixels := fs.Uint64("picture-pixels", embed.DefaultPicturePixels, "width times height of one picture")
	side := fs.Uint("send-pixels-side", embed.DefaultPictureSide, "the longer side a picture is shrunk to before it is sent")

	currency := fs.String("price-currency", "", "the currency of the price, such as EUR; empty is no price")
	in := fs.Uint64("price-input-micros", 0, "millionths of the currency for a million input tokens")
	out := fs.Uint64("price-output-micros", 0, "millionths of the currency for a million output tokens")

	if err := fs.Parse(args); err != nil {
		return o, atoomsocket.Config{}, err
	}
	if *wall == 0 { // 0 is the default, as not giving the flag
		*wall = time.Duration(l.WallMs) * time.Millisecond //nolint:gosec // the default
	}
	switch {
	case *socket == "" || c.Address == "" || fs.NArg() != 0:
		return o, atoomsocket.Config{}, fmt.Errorf("--socket and --address are required, and there are no arguments")
	case *batch == 0 || *batch > embed.MaxTexts || max(*texts, *textTokens, *concurrency, *questions, *pictureTokens, *side) > 1<<30 ||
		*wall < time.Millisecond || *pictureBytes == 0 || *picturePixels == 0 || *side == 0:
		return o, atoomsocket.Config{}, fmt.Errorf("a limit is out of bounds")
	case *currency == "" && (*in != 0 || *out != 0):
		return o, atoomsocket.Config{}, fmt.Errorf("a price needs --price-currency")
	}
	if *reach != "" {
		c.Reach = map[string]model.Reach{"machine": model.ReachMachine, "network": model.ReachNetwork, "hosted": model.ReachHosted}[*reach]
	}
	o.ServerBatch = int(*batch)
	l.Texts, l.TextBytes, l.TextTokens, l.CallBytes = uint32(*texts), *textBytes, uint32(*textTokens), *callBytes //nolint:gosec // bounded above
	l.Concurrency, l.QuestionConcurrency = uint32(*concurrency), uint32(*questions)                               //nolint:gosec // bounded above
	l.WallMs = uint64(*wall / time.Millisecond)
	// The port clears these for a driver that takes no pictures.
	l.PictureBytes, l.PicturePixels, l.SendPixelsSide = *pictureBytes, *picturePixels, uint32(*side) //nolint:gosec // bounded above
	o.PictureTokens = uint32(*pictureTokens)                                                         //nolint:gosec // bounded above
	o.Limits = l
	if *currency != "" {
		c.Price = &model.Price{Currency: *currency, InputPerMillionMicros: *in, OutputPerMillionMicros: *out}
	}
	cfg, err := guard.Config(*socket)
	return o, cfg, err
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	accepts := nodump.Options{Place: place.Here()}
	tel := telemetry{options: otel.Options{
		Service: "atoom-embed-openai",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{embedv1alpha1connect.EmbedServiceName}},
	}}
	var ahead bool
	o, cfg, err := settings(args, &accepts, &tel, &ahead, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "openai serve:", err)
		return 2
	}
	// No core dump holds a text, and no other process of this user reads this one's memory or open files.
	missing, err := nodump.ProcessWith(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if missing {
		_, _ = fmt.Fprintln(stderr, "openai:", nodump.Warning)
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel.options, &tel.metrics, stderr, func(ctx context.Context) int {
		d, err := openai.New(o)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		path, h := d.Handler()
		err = serveBeside(ctx, ahead, d.Renew, func(ctx context.Context) error { return atoomsocket.Serve(ctx, cfg, path, h) })
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "openai:", err)
			return 1
		}
		return 0
	})
}

// serveBeside serves, with renew beside it when the settings ask for that, and returns when both have ended. The renewal ends with
// the server, also with one that could not serve.
func serveBeside(ctx context.Context, ahead bool, renew func(context.Context), serve func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	var renewal sync.WaitGroup
	if ahead {
		renewal.Go(func() { renew(ctx) })
	}
	err := serve(ctx)
	cancel()
	renewal.Wait()
	return err
}
