// Command nats is the thin main of the NATS JetStream driver of the transport port: it serves the transport over one JetStream stream and
// durable consumer, both sides (Capabilities, Emit, Receive and Ack) on one UNIX socket, and does nothing else. The library
// (atoom.id/transport/nats) is the driver; a program that needs the driver inside its own process links the library instead
// and needs no socket.
//
//	nats serve --socket PATH --url URL --stream NAME --subject SUBJECT --consumer NAME --emitter NAME [--create] [--ack-wait D]
//	           [--creds FILE | --token-file FILE] [--tls-ca FILE] [--wait-time D]
//	nats serve --role receive --socket PATH --url URL --stream NAME --consumer NAME [--create [--subject SUBJECT]] [--ack-wait D]
//	           [--creds FILE | --token-file FILE] [--tls-ca FILE] [--wait-time D]
//	           [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	           [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	nats version  (also --version)
//
// The connection is the deployment's: --creds names a NATS credentials file (a user JWT and its seed), --token-file a file that holds a
// token (one the broker maps to a NATS user, a workload's identity token for one); the driver reads them and knows nothing of how they were
// made. Every message emitted through the socket carries the --emitter name, which has no default. --role receive serves Receive and Ack only,
// for a host that only consumes: it takes no --emitter, needs --subject only for --create to make the stream, and refuses Emit and
// Capabilities with unimplemented and the reason unsupported. The socket is guarded
// (atoom.id/socket, docs/socket-guard.md): mode 0600 and the uid of the process by default; --allow-uid names the callers,
// and a caller outside the set is refused with the reason caller. The exit status is 0 on success, 1 on a failure, 2 on a usage error.
//
// A connection that nats.go closes for good (an error of the server that it does not know, for one) ends serve with status 1, after the
// calls under way are answered, so that the supervisor starts the program again.
//
// The log of serve goes to stderr. Telemetry is sent only to the address the standard variables of OpenTelemetry name
// (atoom.id/otel), and the metrics are read at /metrics only with --metrics.
//
// Started by Lambda as the extension atoom-transport-nats (no argument, AWS_LAMBDA_RUNTIME_API set), it serves with the flags of
// ATOOM_TRANSPORT_NATS_ARGS, a JSON array, on /tmp/atoom/transport-nats.sock unless they name --socket, registers with the Extensions API once the
// socket answers and stops on SHUTDOWN (socket.LambdaMain, record 0038).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"sync/atomic"
	"syscall"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"atoom.id/common/secretfile"
	"atoom.id/otel"
	atoomsocket "atoom.id/socket"
	"atoom.id/transport/gen/atoom/transport/v1alpha1/transportv1alpha1connect"
	"atoom.id/transport/nats"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

func main() {
	os.Exit(atoomsocket.LambdaMain(os.Args, []string{"serve"}, os.Stderr, func(args []string) int { return run(args, os.Stdout, os.Stderr) }))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: nats serve|version")
		return 2
	}
	switch args[0] {
	case "version", "--version":
		_, _ = fmt.Fprintln(stdout, versionString())
		return 0
	case "serve":
		return serve(args[1:], stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "nats: unknown command %q (serve or version)\n", args[0])
		return 2
	}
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

func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("nats serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	roleName := fs.String("role", "both", "both (Capabilities, Emit, Receive and Ack) or receive (Receive and Ack only, for a host that only consumes)")
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	url := fs.String("url", "", "the NATS server or servers, comma separated (required)")
	stream := fs.String("stream", "", "the JetStream stream of the log (required)")
	subject := fs.String("subject", "", "the subject an emit publishes to (required, except with --role receive, where it is what --create's stream captures)")
	consumer := fs.String("consumer", "", "the durable consumer that Receive pulls from (required)")
	create := fs.Bool("create", false, "make the stream and the consumer when they are not there")
	ackWait := fs.Duration("ack-wait", nats.DefaultAckWait, "the ack wait of a consumer the driver makes")
	creds := fs.String("creds", "", "a NATS credentials file (user JWT and seed)")
	tokenFile := fs.String("token-file", "", "a file holding the token to present")
	tlsCA := fs.String("tls-ca", "", "a PEM file of the CAs that sign the server's certificate")
	emitter := fs.String("emitter", "", "the emitter name every message emitted through the socket carries (required, except with --role receive, which takes none)")
	wait := fs.Duration("wait-time", nats.DefaultWaitTime, "how long one pull waits for a message")
	tel := otel.Options{
		Service: "atoom-transport-nats",
		Version: versionString(),
		Ports:   &otel.Ports{Serves: []string{transportv1alpha1connect.TransportServiceName}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	role, err := nats.ParseRole(*roleName)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "nats serve: --role is both or receive")
		return 2
	}
	if role == nats.RoleReceive {
		if *socket == "" || *url == "" || *stream == "" || *consumer == "" || fs.NArg() != 0 {
			_, _ = fmt.Fprintln(stderr, "nats serve: --socket, --url, --stream and --consumer are required")
			return 2
		}
		if set(fs, "emitter") {
			_, _ = fmt.Fprintln(stderr, "nats serve: --role receive emits nothing and takes no --emitter")
			return 2
		}
		*emitter = ""
	} else if *socket == "" || *url == "" || *stream == "" || *subject == "" || *consumer == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "nats serve: --socket, --url, --stream, --subject and --consumer are required")
		return 2
	} else if *emitter == "" {
		_, _ = fmt.Fprintln(stderr, "nats serve: --emitter NAME is required: give the name that every message emitted through the socket carries, as the consumer knows this sender")
		return 2
	}
	if *creds != "" && *tokenFile != "" {
		_, _ = fmt.Fprintln(stderr, "nats serve: --creds and --token-file are exclusive")
		return 2
	}
	cfg, err := guard.Config(*socket)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "nats serve:", err)
		return 2
	}
	copts := connOptions(*creds, *tokenFile, *tlsCA, stderr)
	opts := nats.Options{Role: role, Stream: *stream, Subject: *subject, Consumer: *consumer, Create: *create, AckWait: *ackWait, Emitter: *emitter, WaitTime: *wait}
	if _, err := nats.New(withPlaceholder(opts)); err != nil {
		_, _ = fmt.Fprintln(stderr, "nats serve:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		// nats.go closes a connection for good on some errors of the server, and reconnects no more: the serving ends then, and the program
		// fails, so that its supervisor starts it again. Its own Close calls the handler too.
		ctx, end := context.WithCancelCause(ctx)
		defer end(nil)
		var stopping atomic.Bool
		closed := natsgo.ClosedHandler(func(*natsgo.Conn) {
			if stopping.Load() || ctx.Err() != nil {
				return
			}
			// What the server said is not logged: it is the server's text, and may name a user.
			slog.Error("nats: the server closed the connection for good; the program ends", "reason", "engine")
			end(errClosed)
		})
		nc, err := natsgo.Connect(*url, append(copts, closed)...)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "nats: the connection:", err)
			return 1
		}
		defer func() {
			stopping.Store(true)
			nc.Close()
		}()
		js, err := jetstream.New(nc)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "nats: JetStream:", err)
			return 1
		}
		opts.JetStream = js
		host := nats.Host{Serve: func(ctx context.Context, path string, h http.Handler) error {
			return atoomsocket.Serve(ctx, cfg, path, h)
		}}
		if err := nats.Run(ctx, opts, host); err != nil {
			_, _ = fmt.Fprintln(stderr, "nats:", err)
			if errors.Is(err, nats.ErrOptions) {
				return 2
			}
			return 1
		}
		if errors.Is(context.Cause(ctx), errClosed) {
			return 1
		}
		return 0
	})
}

// errClosed ends the serving when the connection is closed and the program did not close it.
var errClosed = errors.New("nats: the connection is closed for good")

// connOptions are the options of the program's connection: what the flags name, and how the connection is kept.
func connOptions(creds, tokenFile, tlsCA string, stderr io.Writer) []natsgo.Option {
	copts := []natsgo.Option{
		natsgo.Name("atoom-transport-nats"), natsgo.MaxReconnects(-1),
		// Without it nats.go closes the connection for good when a server refuses the login twice in a row with the same error, and the
		// program goes on with no connection. The token and the credentials are read anew at every connect, so a login that was late is
		// right at a later try.
		natsgo.IgnoreAuthErrorAbort(),
		// Without it nats.go keeps up to 8 MB of publishes while it has no connection and sends them after the reconnect, when the calls
		// that made them have long ended. Below zero it keeps none: a publish, or a request, fails at once.
		natsgo.ReconnectBufSize(-1),
	}
	switch {
	case creds != "":
		copts = append(copts, natsgo.UserCredentials(creds))
	case tokenFile != "":
		// Read at every connect, so that a token the deployment renews (a projected workload token) is the current one.
		copts = append(copts, natsgo.TokenHandler(func() string {
			token, err := secretfile.Secret(tokenFile)
			if err != nil {
				// The handler cannot fail a connect: the server refuses the empty token, and this says why. The error holds no path.
				_, _ = fmt.Fprintln(stderr, "nats: the token file:", err)
			}
			return token
		}))
	}
	if tlsCA != "" {
		copts = append(copts, natsgo.RootCAs(tlsCA))
	}
	return copts
}

// set says whether the flag name was given on the command line.
func set(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) { found = found || f.Name == name })
	return found
}

// withPlaceholder fills the connection with a placeholder, so that the options are checked before a connection is made.
func withPlaceholder(o nats.Options) nats.Options {
	o.JetStream = placeholder{}
	return o
}

type placeholder struct{ jetstream.JetStream }
