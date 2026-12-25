// Command openai is the thin main of the model driver for servers with the OpenAI shape: it serves the port on a UNIX socket, and
// does nothing else. The library (atoom.id/model/openai) is the driver.
//
//	openai [serve] --socket PATH --address URL --model NAME --engine-version V --service NAME --reach machine|network|hosted
//	              [--region NAME]... [--token-file FILE] [limits, price and engine flags]
//	              [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	openai version  (also --version)
//
// The flags, the limits and their defaults are in the driver's README. The socket is guarded (atoom.id/socket,
// docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0 on success, 1 on a failure and 2 on
// a usage error.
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

	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
	"atoom.id/model/openai"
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

// settings reads the flags of serve into the options of the driver and the path of the socket.
func settings(args []string, stderr io.Writer) (openai.Options, atoomsocket.Config, error) {
	fs := flag.NewFlagSet("openai serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	l := openai.DefaultLimits()
	var o openai.Options
	fs.StringVar(&o.Address, "address", "", "the server: http://host:port, https://... or unix:/path (required)")
	fs.BoolVar(&o.AllowPlainHTTP, "allow-plain-http", false, "speak http without TLS to an address that is not loopback")
	fs.StringVar(&o.Model, "model", "", "the model the server is asked for (required)")
	fs.StringVar(&o.ModelVersion, "model-version", "", "the version or digest of the model")
	fs.StringVar(&o.EngineName, "engine-name", openai.DefaultEngineName, "the serving program")
	fs.StringVar(&o.EngineVersion, "engine-version", "", "the version of the serving program (required)")
	fs.StringVar(&o.Service, "service", "", "where the model runs, as every answer says (required)")
	reach := fs.String("reach", "", "how far the input travels: machine, network or hosted (required)")
	fs.Func("region", "a region where a hosted service may process the input (repeatable)", func(s string) error {
		o.Regions = append(o.Regions, s)
		return nil
	})
	fs.StringVar(&o.TokenFile, "token-file", "", "the file of the bearer token, read at each call")
	fs.BoolVar(&o.TextOnly, "text-only", false, "the model takes no pictures")
	fs.StringVar(&o.Thinking, "thinking", "", "on or off; empty leaves it to the server")
	fs.Float64Var(&o.Temperature, "temperature", 0, "the temperature of the sampling, 0 to 2")
	fs.StringVar(&o.ServerShrinking, "server-shrinking", "", "how the server shrinks pictures by itself, such as image-max-tokens=1024")

	fs.Uint64Var(&l.TextBytes, "text-bytes", l.TextBytes, "instructions, text and schema of one task")
	pictures := fs.Uint("pictures", uint(l.Pictures), "pictures in one task")
	fs.Uint64Var(&l.PictureBytes, "picture-bytes", l.PictureBytes, "one picture as it comes")
	fs.Uint64Var(&l.PicturePixels, "picture-pixels", l.PicturePixels, "width times height of one picture as it comes")
	side := fs.Uint("picture-side", uint(l.SendPixelsSide), "the longer side a picture is shrunk to")
	output := fs.Uint("output-tokens", uint(l.OutputTokens), "the most tokens a task may ask for")
	contextTokens := fs.Uint("context-tokens", 0, "the context of the server, for Capabilities; 0 is not stated")
	fs.Uint64Var(&l.AnswerBytes, "answer-bytes", l.AnswerBytes, "the largest answer, at most 3 MiB")
	wall := fs.Duration("wall", time.Duration(l.WallMs)*time.Millisecond, "the longest one call may take") //nolint:gosec // the default
	concurrency := fs.Uint("concurrency", uint(l.Concurrency), "calls at once")

	currency := fs.String("price-currency", "", "the currency of the price, such as EUR; empty is no price")
	in := fs.Uint64("price-input-micros", 0, "millionths of the currency for a million input tokens")
	out := fs.Uint64("price-output-micros", 0, "millionths of the currency for a million output tokens")

	if err := fs.Parse(args); err != nil {
		return o, atoomsocket.Config{}, err
	}
	switch {
	case *socket == "" || o.Address == "" || fs.NArg() != 0:
		return o, atoomsocket.Config{}, fmt.Errorf("--socket and --address are required, and there are no arguments")
	case max(*pictures, *side, *output, *contextTokens) > 1<<30 || *concurrency > 1024 || *wall < time.Millisecond:
		return o, atoomsocket.Config{}, fmt.Errorf("a limit is out of bounds")
	case *currency == "" && (*in != 0 || *out != 0):
		return o, atoomsocket.Config{}, fmt.Errorf("a price needs --price-currency")
	}
	if *reach != "" {
		o.Reach = modelv1alpha1.Reach(modelv1alpha1.Reach_value["REACH_"+strings.ToUpper(*reach)])
	}
	l.Pictures, l.SendPixelsSide, l.OutputTokens = uint32(*pictures), uint32(*side), uint32(*output) //nolint:gosec // bounded above
	l.ContextTokens, l.Concurrency = uint32(*contextTokens), uint32(*concurrency)                    //nolint:gosec // bounded above
	l.WallMs = uint64(*wall / time.Millisecond)
	o.Limits = l
	if *currency != "" {
		o.Price = &modelv1alpha1.Price{Currency: *currency, InputPerMillionMicros: *in, OutputPerMillionMicros: *out}
	}
	cfg, err := guard.Config(*socket)
	return o, cfg, err
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	o, cfg, err := settings(args, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "openai serve:", err)
		return 2
	}
	d, err := openai.New(o)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	path, h := d.Handler()
	if err := atoomsocket.Serve(ctx, cfg, path, h); err != nil {
		_, _ = fmt.Fprintln(stderr, "openai:", err)
		return 1
	}
	return 0
}
