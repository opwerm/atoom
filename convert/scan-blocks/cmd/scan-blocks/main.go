// Command scan-blocks is the thin main of the convert driver that reads pictures block by block, with a layout server and a vision
// model on a server with the OpenAI shape: it serves the port on a UNIX socket, and does nothing else. The library
// (atoom.id/convert/scan-blocks) is the driver.
//
//	scan-blocks [serve] --socket PATH --address URL --model NAME --engine-version V --service NAME --reach machine|network|hosted
//	                    --layout-address URL --layout-reach machine|network --layout-build BUILD
//	                    [--region NAME]... [--token-file FILE] [words, limits, price and engine flags]
//	                    [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	                    [--allow-memory-read-by-same-user]
//	                    [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	scan-blocks version  (also --version)
//
// The flags, the limits and their defaults are in the driver's README. The socket is guarded (atoom.id/socket,
// docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0 on success, 1 on a failure and 2 on
// a usage error.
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
	"time"

	"atoom.id/common/nodump"
	"atoom.id/common/place"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	scanblocks "atoom.id/convert/scan-blocks"
	"atoom.id/model"
	client "atoom.id/model/openai"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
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
	_, _ = fmt.Fprintln(stderr, "usage: scan-blocks serve|version")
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

var reaches = map[string]model.Reach{"machine": model.ReachMachine, "network": model.ReachNetwork, "hosted": model.ReachHosted}

// settings reads the flags of serve into the options of the driver, the path of the socket and the telemetry.
func settings(args []string, accepts *nodump.Options, tel *telemetry, stderr io.Writer) (scanblocks.Options, atoomsocket.Config, error) {
	fs := flag.NewFlagSet("scan-blocks serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	accepts.Register(fs)
	tel.metrics.Register(fs)
	tel.options.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	l := scanblocks.DefaultLimits()
	var o scanblocks.Options
	c := &o.Client
	fs.StringVar(&c.Address, "address", "", "the model server: http://host:port, https://... or unix:/path (required)")
	fs.BoolVar(&c.AllowPlainHTTP, "allow-plain-http", false, "speak http without TLS to a model server that is not loopback")
	fs.StringVar(&c.Model, "model", "", "the model the server is asked for (required)")
	fs.StringVar(&c.ModelVersion, "model-version", "", "the version or digest of the model")
	fs.StringVar(&c.EngineName, "engine-name", client.DefaultEngineName, "the serving program")
	fs.StringVar(&c.EngineVersion, "engine-version", "", "the version of the serving program (required)")
	fs.StringVar(&c.Service, "service", "", "where the model runs, as every answer says (required)")
	reach := fs.String("reach", "", "how far a piece of the picture travels: machine, network or hosted (required)")
	fs.Func("region", "a region where a hosted service may process the picture (repeatable)", func(s string) error {
		c.Regions = append(c.Regions, s)
		return nil
	})
	fs.StringVar(&c.TokenFile, "token-file", "", "the file of the bearer token of the model server, read at each call")
	fs.StringVar(&c.Thinking, "thinking", "", "on or off; empty leaves it to the server")
	fs.StringVar(&c.ServerShrinking, "server-shrinking", "", "how the server shrinks pictures by itself, such as image-max-tokens=1280")

	fs.StringVar(&o.Layout.Address, "layout-address", "", "the layout server: http://host:port, https://... or unix:/path (required)")
	fs.BoolVar(&o.Layout.AllowPlainHTTP, "layout-allow-plain-http", false, "speak http without TLS to a layout server that is not loopback")
	layoutReach := fs.String("layout-reach", "", "how far the picture travels to the layout server: machine or network (required)")
	fs.StringVar(&o.Layout.Build, "layout-build", "", "what the layout server must say its build is (required)")

	fs.StringVar(&o.TextWords, "words-text", scanblocks.DefaultTextWords, "what the model is asked of a block of text")
	fs.StringVar(&o.TableWords, "words-table", scanblocks.DefaultTableWords, "what the model is asked of a table")
	fs.StringVar(&o.FormulaWords, "words-formula", scanblocks.DefaultFormulaWords, "what the model is asked of a formula")
	fs.Uint64Var(&o.TextBytes, "text-bytes", scanblocks.DefaultTextBytes, "the text that is kept; more is cut and marked")
	output := fs.Uint("output-tokens", scanblocks.DefaultOutputTokens, "the most tokens one piece may use")
	fs.Uint64Var(&l.PictureBytes, "picture-bytes", l.PictureBytes, "one picture as it comes")
	fs.Uint64Var(&l.PicturePixels, "picture-pixels", l.PicturePixels, "width times height of one picture as it comes")
	side := fs.Uint("picture-side", uint(l.SendPixelsSide), "the longer side a piece is shrunk to")
	wall := fs.Duration("wall", time.Duration(l.WallMs)*time.Millisecond, "the longest one page may take") //nolint:gosec // the default
	concurrency := fs.Uint("concurrency", uint(l.Concurrency), "pages at once")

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
	case *socket == "" || c.Address == "" || o.Layout.Address == "" || fs.NArg() != 0:
		return o, atoomsocket.Config{}, fmt.Errorf("--socket, --address and --layout-address are required, and there are no arguments")
	case max(*side, *output) > 1<<30 || *concurrency > 1024 || *wall < time.Millisecond:
		return o, atoomsocket.Config{}, fmt.Errorf("a limit is out of bounds")
	case *currency == "" && (*in != 0 || *out != 0):
		return o, atoomsocket.Config{}, fmt.Errorf("a price needs --price-currency")
	}
	c.Reach, o.Layout.Reach = reaches[*reach], reaches[*layoutReach]
	o.OutputTokens = uint32(*output)                                      //nolint:gosec // bounded above
	l.SendPixelsSide, l.Concurrency = uint32(*side), uint32(*concurrency) //nolint:gosec // bounded above
	l.WallMs = uint64(*wall / time.Millisecond)
	c.Limits = l
	if *currency != "" {
		c.Price = &model.Price{Currency: *currency, InputPerMillionMicros: *in, OutputPerMillionMicros: *out}
	}
	cfg, err := guard.Config(*socket)
	return o, cfg, err
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	accepts := nodump.Options{Place: place.Here()}
	tel := telemetry{options: otel.Options{
		Service: "atoom-convert-scan-blocks",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{convertv1alpha1connect.ConvertServiceName}},
	}}
	o, cfg, err := settings(args, &accepts, &tel, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "scan-blocks serve:", err)
		return 2
	}
	// No core dump holds a file, and no other process of this user reads this one's memory or open files.
	missing, err := nodump.ProcessWith(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if missing {
		_, _ = fmt.Fprintln(stderr, "scan-blocks:", nodump.Warning)
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel.options, &tel.metrics, stderr, func(ctx context.Context) int {
		d, err := scanblocks.New(o)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		path, h := d.Handler()
		if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
			_, _ = fmt.Fprintln(stderr, "scan-blocks:", err)
			return 1
		}
		return 0
	})
}
