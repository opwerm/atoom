// Command receiver is the thin main of atoom.id/blob/receiver: it takes files from other machines over TLS and lets each add only
// (record 0089), and does nothing else.
//
//	receiver [serve] --root DIR --listen ADDR --tls-cert FILE --tls-key FILE --spiffe-trust-domain NAME --spiffe-bundle FILE
//	                 [--max-bytes N] [--max-unaccepted N] [--accept-timeout DURATION] [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	receiver version  (also --version)
//
// A machine is known by its certificate, spiffe://<trust-domain>/host/<name>, and writes below DIR/<name>. The server's certificate
// and the bundle are read again when they change. The exit status is 0 on success, 1 on a failure and 2 on a usage error.
//
// The log goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name (atoom.id/otel), and
// the metrics are read at /metrics only with --metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/blob/receiver"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
	"atoom.id/socket/spiffe"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

const usage = "usage: receiver serve|version"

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
	_, _ = fmt.Fprintln(stderr, usage)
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

type flags struct {
	root, listen, cert, key, trustDomain, bundle string
	maxBytes                                     int64
	maxUnaccepted                                int
	acceptTimeout                                time.Duration
}

// listener is the configuration of the network listener of the flags; the authenticator and the rule are the caller's.
func (f flags) listener() atoomsocket.TLSConfig {
	return atoomsocket.TLSConfig{
		Listen: f.listen, CertFile: f.cert, KeyFile: f.key, ReadMaxBytes: f.maxBytes,
		MaxUnaccepted: f.maxUnaccepted, AcceptTimeout: f.acceptTimeout,
	}
}

// telemetry is what the program says about itself to atoom.id/otel, and what its flags say about it.
type telemetry struct {
	options otel.Options
	metrics atoomsocket.Metrics
}

func settings(args []string, tel *telemetry, stderr io.Writer) (flags, error) {
	var f flags
	fs := flag.NewFlagSet("receiver serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tel.metrics.Register(fs)
	tel.options.Register(fs)
	fs.StringVar(&f.root, "root", "", "the directory the files are kept in, of this user, mode 0750 or closer (required)")
	fs.StringVar(&f.listen, "listen", "", "the TCP address to listen on, host:port (required)")
	fs.StringVar(&f.cert, "tls-cert", "", "the PEM file of the server certificate, with its chain (required)")
	fs.StringVar(&f.key, "tls-key", "", "the PEM file of its key (required)")
	fs.StringVar(&f.trustDomain, "spiffe-trust-domain", "", "the trust domain of the machines (required)")
	fs.StringVar(&f.bundle, "spiffe-bundle", "", "the PEM file of that trust domain's CA certificates (required)")
	fs.Int64Var(&f.maxBytes, "max-bytes", atoomsocket.DefaultReadMaxBytes, "the most bytes of one message, a file with its path")
	fs.IntVar(&f.maxUnaccepted, "max-unaccepted", atoomsocket.DefaultMaxUnaccepted, "how many connections with no accepted call there are at once")
	fs.DurationVar(&f.acceptTimeout, "accept-timeout", atoomsocket.DefaultAcceptTimeout, "how long a connection may stay with no accepted call")
	if err := fs.Parse(args); err != nil {
		return f, err
	}
	switch {
	case fs.NArg() != 0 || f.root == "" || f.listen == "" || f.cert == "" || f.key == "" || f.trustDomain == "" || f.bundle == "":
		return f, errors.New("--root, --listen, --tls-cert, --tls-key, --spiffe-trust-domain and --spiffe-bundle are required, and there are no arguments")
	case f.maxBytes <= 0:
		return f, errors.New("--max-bytes is not a positive number")
	case f.maxUnaccepted <= 0:
		return f, errors.New("--max-unaccepted is not a positive number")
	case f.acceptTimeout <= 0:
		return f, errors.New("--accept-timeout is not a positive duration")
	}
	return f, nil
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	// The listener serves the port alone, and admits machines that the program knows, not the traceparent they send
	// (TrustTraceparent stays false).
	tel := telemetry{options: otel.Options{
		Service: "atoom-blob-receiver",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{blobv1alpha1connect.BlobServiceCreateProcedure}},
	}}
	f, err := settings(args, &tel, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "receiver serve:", err)
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "receiver:", err)
		return 1
	}
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel.options, &tel.metrics, stderr, func(ctx context.Context) int {
		v, err := spiffe.New(ctx, spiffe.Options{TrustDomain: f.trustDomain, Forms: spiffe.FormHost, BundleFile: f.bundle})
		if err != nil {
			return fail(err)
		}
		s, err := receiver.New(receiver.Options{Root: f.root})
		if err != nil {
			return fail(err)
		}
		defer func() { _ = s.Close() }()
		path, h := s.Handler()
		cfg := f.listener()
		cfg.Authenticator, cfg.Allow = atoomsocket.SPIFFEAuthenticator(v), s.Allow()
		if err := atoomsocket.ServeTLS(ctx, cfg, path, h); err != nil {
			return fail(err)
		}
		return 0
	})
}
