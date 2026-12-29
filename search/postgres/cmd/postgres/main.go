// Command postgres is the thin main of the PostgreSQL search driver: it serves the two sides of the search port over the tables of one
// PostgreSQL schema, each on a UNIX socket, and does nothing else. The library (atoom.id/search/postgres) is the driver; a Go program links
// it instead and needs no socket.
//
//	postgres serve --declaration FILE --socket PATH --read-socket PATH [connection] [--schema NAME] [--approximate-vectors]
//	               [--allow-uid UID]... [--read-allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE]
//	               [--metrics HOST:PORT|unix:PATH] [--otel-allow-plain-http]
//	postgres version  (also --version)
//
// The connection is --dsn (a libpq connection string; without it the libpq environment variables PGHOST, PGSSLMODE and the others),
// and the explicit values that replace what it says: --host, --port, --database, --user, --password-file, --max-conns, and TLS with
// --tls-ca, --tls-cert, --tls-key and --tls-server-name (verify-full; the certificate and the key are read again at each new connection).
// The declaration is the JSON form of atoom.search.v1alpha1.Declaration. serve waits up to a minute for the server, makes the tables if
// they are absent and refuses those of another build (exit 3). The two sockets serve the vector services too, which refuse their calls
// in a database without the extension vector. The sockets are guarded (atoom.id/socket, docs/socket-guard.md). The exit
// status is 0 on success, 1 on a failure, 2 on a usage error, 3 for a schema of another build.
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
	"syscall"
	"time"

	"atoom.id/otel"
	"atoom.id/search/engine"
	"atoom.id/search/engine/host"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/search/postgres"
	atoomsocket "atoom.id/socket"
)

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

// startWait is how long serve waits for the server: a driver that starts with its database may begin first.
var startWait = time.Minute

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: postgres serve|version")
		return 2
	}
	switch args[0] {
	case "version", "--version":
		_, _ = fmt.Fprintln(stdout, host.Version(version))
		return 0
	case "serve":
		return serve(args[1:], stderr)
	}
	_, _ = fmt.Fprintf(stderr, "postgres: unknown command %q (serve or version)\n", args[0])
	return 2
}

func serve(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("postgres serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f host.Flags
	f.Register(fs)
	var s postgres.Settings
	fs.StringVar(&s.DSN, "dsn", "", "a libpq connection string (keyword/value or URL); empty reads PGHOST and the other libpq variables")
	fs.StringVar(&s.Host, "host", "", "the server's host, replacing the connection string's")
	port := fs.Uint("port", 0, "the server's port, replacing the connection string's")
	fs.StringVar(&s.Database, "database", "", "the database, replacing the connection string's")
	fs.StringVar(&s.User, "user", "", "the role to connect as, replacing the connection string's")
	fs.StringVar(&s.PasswordFile, "password-file", "", "a file holding the password, read at each new connection")
	fs.StringVar(&s.TLSCA, "tls-ca", "", "the PEM file of the server's certificate authority: TLS with the server's certificate and name verified")
	fs.StringVar(&s.TLSCert, "tls-cert", "", "the PEM file of the client certificate (needs --tls-ca and --tls-key)")
	fs.StringVar(&s.TLSKey, "tls-key", "", "the PEM file of the client certificate's key")
	fs.StringVar(&s.TLSServerName, "tls-server-name", "", "the name the server's certificate must hold; empty is the host")
	conns := fs.Uint("max-conns", 0, "how many queries run at once; 0 is the pool's default")
	schema := fs.String("schema", postgres.DefaultSchema, "the PostgreSQL schema of the search's tables")
	approximate := fs.Bool("approximate-vectors", false, "make and ask an approximate index of the vectors (needs pgvector 0.8 or newer)")
	tel := otel.Options{
		Service: "atoom-search-postgres",
		Version: host.Version(version),
		Ports: &otel.Ports{Serves: []string{
			searchv1alpha1connect.SearchWriteServiceName, searchv1alpha1connect.SearchReadServiceName,
			searchv1alpha1connect.SearchVectorWriteServiceName, searchv1alpha1connect.SearchVectorReadServiceName,
		}},
	}
	var metrics atoomsocket.Metrics
	metrics.Register(fs)
	tel.Register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fail := func(code int, err error) int {
		_, _ = fmt.Fprintln(stderr, "postgres serve:", err)
		return code
	}
	if *port > 65535 || *conns > 1000 || fs.NArg() != 0 {
		return fail(2, errors.New("--port is at most 65535, --max-conns at most 1000, and there are no arguments"))
	}
	s.Port, s.MaxConns = uint16(*port), int32(*conns)
	if err := postgres.CheckSchemaName(*schema); err != nil {
		return fail(2, err)
	}
	h, err := f.New()
	if err != nil {
		return fail(2, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The driver is made inside, so that it takes the logger that sends.
	return otel.Run(ctx, tel, &metrics, stderr, func(ctx context.Context) int {
		d, err := open(ctx, postgres.Options{Settings: s, PGSchema: *schema, Schema: h.Schema, WordLists: h.WordLists, ApproximateVectors: *approximate}, stderr)
		if errors.Is(err, engine.ErrWords) {
			return fail(2, err)
		}
		if errors.Is(err, engine.ErrBuild) {
			return fail(3, err)
		}
		if err != nil {
			return fail(1, err)
		}
		defer d.Close()
		write, read := host.Side{}, host.Side{}
		write.Path, write.Handler = d.VectorWriteHandler()
		read.Path, read.Handler = d.VectorReadHandler()
		if err := h.ServeWith(ctx, d.Service, []host.Side{write}, []host.Side{read}); err != nil {
			return fail(1, err)
		}
		return 0
	})
}

// open tries again every second for startWait.
func open(ctx context.Context, o postgres.Options, stderr io.Writer) (*postgres.Driver, error) {
	for end := time.Now().Add(startWait); ; {
		try, cancel := context.WithTimeout(ctx, time.Until(end)+time.Second)
		d, err := postgres.Open(try, o)
		cancel()
		if err == nil || errors.Is(err, engine.ErrWords) || errors.Is(err, engine.ErrBuild) || time.Now().After(end) {
			return d, err
		}
		_, _ = fmt.Fprintln(stderr, "postgres: the server is not ready; trying again:", err)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Second):
		}
	}
}
