// Command service is the thin main of the key-service key driver: it serves the key port's root layer over a service of the seal
// contract, on a UNIX socket, and does nothing else. The library (atoom.id/key/service) is the driver.
//
//	service serve --socket PATH --address ADDRESS... --seal-purpose NAME --purposes FILE
//	              [--ca-file FILE] [--server-name NAME] [--token-file FILE] [--cert-file FILE --key-file FILE]
//	              [--scope-prefix PREFIX] [--target ROOT=PURPOSE/SCOPE]... [--proof ROOT=FILE]... [--max-calls N] [--max-batch N] [--try-timeout DURATION]
//	              [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE] [--allow-memory-read-by-same-user]
//	service check the flags of serve without those of the socket
//	service proof the flags of check, and --root NAME --out FILE
//	service version  (also --version)
//
// --purposes names the JSON file in which the host declares its purposes: a name, the algorithm ROOT and the operations of each
// (atoom.id/key/purpose). No flag and no variable takes a token: a token is read from a file. check holds every declared root to the
// service and says what is wrong; serve does the same before it serves. proof writes the blob that --proof of a process that only
// decrypts opens at its start.
//
// A declaration with a ROOT purpose that decrypts or encrypts carries key material through this process, so it first hardens the process
// (atoom.id/common/harden, records 0049 and 0055), and then runs on Linux only.
//
// The socket is guarded (atoom.id/socket, docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0
// on success, 1 on a refusal or a failure, 2 on a usage error, and 75 when the key service is away, locked or busy: start it again.
//
// Started by Lambda as the extension atoom-key-service, it serves with the flags of ATOOM_KEY_SERVICE_ARGS, registers with the
// Extensions API once its socket answers, and stops on SHUTDOWN (socket.LambdaMain, records 0038 and 0085).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"atoom.id/common/harden"
	"atoom.id/common/place"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
	atoomsocket "atoom.id/socket"
)

// exitAway is the exit status of a start that found the key service away (sysexits EX_TEMPFAIL).
const exitAway = 75

// version is stamped at build time (-ldflags "-X main.version=..."); a build without it reports the module version.
var version = ""

// hardenProcess and onSwapLoss are those of package harden; a test has its own, so that it does not harden itself.
var (
	hardenProcess = harden.ProcessWith
	onSwapLoss    = harden.OnSwapLoss
)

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
	case verb == "check":
		return check(ctx, args[1:], stderr)
	case verb == "proof":
		return proof(ctx, args[1:], stderr)
	case strings.HasPrefix(verb, "-"):
		// A container names flags alone.
		return serve(ctx, args, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: service serve|check|proof|version")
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

// pairs registers a repeatable flag NAME=VALUE, once for a name.
func pairs(fs *flag.FlagSet, name, usage string, add func(key, value string) error) {
	seen := map[string]bool{}
	fs.Func(name, usage, func(s string) error {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" || v == "" || seen[k] {
			return errors.New("want NAME=VALUE, once for a name")
		}
		seen[k] = true
		return add(k, v)
	})
}

// driverFlags registers the flags of the driver on fs and returns what reads them into options after the parse.
func driverFlags(fs *flag.FlagSet) func() (service.Options, error) {
	var o service.Options
	fs.Func("address", "the key service: host:port or https://host:port; http://IP:port of a loopback address; unix:/path (repeatable, asked in this order)", func(s string) error {
		o.Addresses = append(o.Addresses, s)
		return nil
	})
	fs.StringVar(&o.ServerName, "server-name", "", "the name of the server's certificate, when it is not the host of the address")
	fs.StringVar(&o.CAFile, "ca-file", "", "the PEM file of the authorities of the server's certificate (required with TLS)")
	fs.StringVar(&o.TokenFile, "token-file", "", "the file of a bearer token, read at each call")
	fs.StringVar(&o.CertFile, "cert-file", "", "the PEM file of the client certificate")
	fs.StringVar(&o.KeyFile, "key-file", "", "the PEM file of its key")
	fs.StringVar(&o.SealPurpose, "seal-purpose", "", "the seal purpose of the service for the roots")
	fs.StringVar(&o.ScopePrefix, "scope-prefix", "", "put before a root's name to make its scope")
	fs.IntVar(&o.MaxCalls, "max-calls", service.DefaultMaxCalls, "the most calls to the service at once")
	fs.IntVar(&o.MaxBatch, "max-batch", service.DefaultMaxBatch, "the most opens gathered into one call, 1 to 64")
	fs.DurationVar(&o.TryTimeout, "try-timeout", service.DefaultTryTimeout, "the longest one call to one address may take")
	pairs(fs, "target", "ROOT=PURPOSE/SCOPE: the seal purpose and scope of a root (repeatable)", func(root, v string) error {
		p, scope, ok := strings.Cut(v, "/")
		if !ok || p == "" || scope == "" {
			return errors.New("want ROOT=PURPOSE/SCOPE")
		}
		if o.Targets == nil {
			o.Targets = map[string]service.Target{}
		}
		o.Targets[root] = service.Target{Purpose: p, Scope: scope}
		return nil
	})
	pairs(fs, "proof", "ROOT=FILE: the proof of a root that only decrypts (repeatable)", func(root, file string) error {
		if o.Proofs == nil {
			o.Proofs = map[string]string{}
		}
		o.Proofs[root] = file
		return nil
	})
	purposes := fs.String("purposes", "", "the JSON file of the purposes the host declares (required)")
	return func() (service.Options, error) {
		if len(o.Addresses) == 0 || *purposes == "" || fs.NArg() != 0 {
			return o, errors.New("--address and --purposes are required, and there are no arguments")
		}
		decls, err := readPurposes(*purposes)
		o.Purposes = decls
		return o, err
	}
}

// readPurposes reads the declaration file.
func readPurposes(path string) ([]purpose.Declaration, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the operator's
	if err != nil {
		return nil, errors.New("the file of --purposes cannot be read")
	}
	defer func() { _ = f.Close() }()
	set, err := purpose.Parse(f)
	if err != nil {
		return nil, err
	}
	return set.List(), nil
}

// hardened takes the steps of record 0049 when the declaration carries key material through the process (record 0055), and says whether
// the start goes on. stop ends the serving when swap appears; the process then exits with harden.ExitCodeSwapLoss.
func hardened(decls []purpose.Declaration, accepts harden.Options, stop func(), stderr io.Writer) bool {
	if !service.BringsKeyMaterial(decls) {
		return true
	}
	onSwapLoss(func(reason error) {
		_, _ = fmt.Fprintln(stderr, "service: swap found while running without a memory lock, stopping:", reason)
		stop()
	})
	r, err := hardenProcess(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "service:", err)
		return false
	}
	_, _ = fmt.Fprintln(stderr, "service: process hardened:", r)
	return true
}

// say writes an error of the driver under the program's name, once: the library's errors begin with the same word.
func say(stderr io.Writer, err error) {
	_, _ = fmt.Fprintln(stderr, "service:", strings.TrimPrefix(err.Error(), "service: "))
}

// peerName names the caller of a call for the journal: the uid that the kernel gave for the other end of the socket, or "".
func peerName(ctx context.Context) string {
	p, ok := atoomsocket.PeerFromContext(ctx)
	if !ok {
		return ""
	}
	return fmt.Sprintf("uid %d", p.UID)
}

// failed says why a start or a check ended, and with which status.
func failed(stderr io.Writer, err error) int {
	say(stderr, err)
	if errors.Is(err, service.ErrUnavailable) {
		return exitAway
	}
	return 1
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("service serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guard atoomsocket.Flags
	guard.Register(fs)
	accepts := harden.Options{Place: place.Here()}
	accepts.Register(fs)
	socket := fs.String("socket", "", "the UNIX socket to serve on (required)")
	options := driverFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	opts, err := options()
	if err == nil && *socket == "" {
		err = errors.New("--socket is required")
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "service serve:", err)
		return 2
	}
	cfg, err := guard.Config(*socket)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "service serve:", err)
		return 2
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Before the first request: from then on a token and key material are in the process.
	if !hardened(opts.Purposes, accepts, stop, stderr) {
		return 1
	}
	opts.Caller = peerName
	host := service.Host{Serve: func(ctx context.Context, path string, h http.Handler) error {
		return atoomsocket.Serve(ctx, cfg, path, h)
	}}
	if err := service.Run(ctx, opts, host); err != nil {
		return failed(stderr, err)
	}
	return 0
}

// once is check and proof up to the driver: the flags, the hardening and New.
func once(fs *flag.FlagSet, args []string, ready func() error, stderr io.Writer) (*service.Service, int) {
	accepts := harden.Options{Place: place.Here()}
	accepts.Register(fs)
	options := driverFlags(fs)
	if err := fs.Parse(args); err != nil {
		return nil, 2
	}
	opts, err := options()
	if err == nil {
		err = ready()
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, fs.Name()+":", err)
		return nil, 2
	}
	// The check of a root that decrypts opens only the check value, and no key of a host's. It hardens all the same: the same rule as
	// serve, and no second one to get wrong.
	if !hardened(opts.Purposes, accepts, func() {}, stderr) {
		return nil, 1
	}
	svc, err := service.New(opts)
	if err != nil {
		say(stderr, err)
		return nil, 2
	}
	return svc, 0
}

func check(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("service check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	svc, code := once(fs, args, func() error { return nil }, stderr)
	if svc == nil {
		return code
	}
	defer svc.Close()
	if err := svc.Check(ctx); err != nil {
		return failed(stderr, err)
	}
	return 0
}

func proof(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("service proof", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "", "the root of the proof (required): declared with encrypt")
	out := fs.String("out", "", "the file to write; it must not exist (required)")
	svc, code := once(fs, args, func() error {
		if *root == "" || *out == "" {
			return errors.New("--root and --out are required")
		}
		return nil
	}, stderr)
	if svc == nil {
		return code
	}
	defer svc.Close()
	blob, err := svc.Proof(ctx, *root)
	if err != nil {
		return failed(stderr, err)
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // the path is the operator's; the blob is no secret
	if err == nil {
		_, err = f.Write(blob)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "service proof: the file of --out cannot be written, or exists")
		return 1
	}
	return 0
}
