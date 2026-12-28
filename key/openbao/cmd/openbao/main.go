// Command openbao is the thin main of the OpenBao key driver: it serves the key port over keys of OpenBao's Transit engine, on a UNIX
// socket, and does nothing else. The library (atoom.id/key/openbao) is the driver.
//
//	openbao serve --socket PATH --address URL --purposes FILE (--token-file FILE | --jwt-file FILE --role NAME [--auth-mount PATH])
//	              [--ca-file FILE] [--mount PATH] [--key-prefix PREFIX] [--key PURPOSE=NAME]...
//	              [--allow-uid UID]... [--allow-any-uid] [--socket-gid GID] [--socket-mode MODE] [--allow-memory-read-by-same-user]
//	openbao check the flags of serve without those of the socket
//	openbao version  (also --version)
//
// --purposes names the JSON file in which the host declares its purposes: a name, an algorithm (ES384, ES256, RS256 or ROOT) and the
// operations of each (atoom.id/key/purpose). No flag and no variable takes a token: a token or a JWT is read from a file. check reads
// every declared key and says what is wrong; serve does the same before it serves.
//
// A declaration with a ROOT purpose that decrypts or encrypts carries key material through this process, so it first hardens the process
// (atoom.id/common/harden, records 0049 and 0055), and then runs on Linux only.
//
// The socket is guarded (atoom.id/socket, docs/socket-guard.md): mode 0600 and the uid of the process by default. The exit status is 0
// on success, 1 on a refusal or a failure, 2 on a usage error.
//
// Started by Lambda as the extension atoom-key-openbao, it serves with the flags of ATOOM_KEY_OPENBAO_ARGS, registers with the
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
	"atoom.id/key/openbao"
	"atoom.id/key/purpose"
	atoomsocket "atoom.id/socket"
)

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
	case strings.HasPrefix(verb, "-"):
		// A container names flags alone.
		return serve(ctx, args, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: openbao serve|check|version")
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

// driverFlags registers the flags of the driver on fs and returns what reads them into options after the parse.
func driverFlags(fs *flag.FlagSet) func() (openbao.Options, error) {
	var o openbao.Options
	fs.StringVar(&o.Address, "address", "", "OpenBao: https://host:port (required); http for a loopback IP address only")
	fs.StringVar(&o.CAFile, "ca-file", "", "the PEM file of the authorities of the server's certificate; empty is the system's")
	fs.StringVar(&o.Mount, "mount", openbao.DefaultMount, "where the Transit engine is mounted")
	fs.StringVar(&o.KeyPrefix, "key-prefix", openbao.DefaultKeyPrefix, "put before a purpose to name its key")
	fs.Func("key", "PURPOSE=NAME: the key of a purpose, instead of the prefix and the purpose (repeatable)", func(s string) error {
		p, name, ok := strings.Cut(s, "=")
		if !ok || p == "" || name == "" || o.KeyNames[p] != "" {
			return errors.New("want PURPOSE=NAME, once for a purpose")
		}
		if o.KeyNames == nil {
			o.KeyNames = map[string]string{}
		}
		o.KeyNames[p] = name
		return nil
	})
	fs.StringVar(&o.TokenFile, "token-file", "", "the file of an OpenBao token, read at each request")
	fs.StringVar(&o.JWTFile, "jwt-file", "", "the file of a JWT to log in with, instead of a token file")
	fs.StringVar(&o.Role, "role", "", "the role of the login")
	// Empty is openbao.DefaultAuthMount: a value here would be one that does not go with a token file.
	fs.StringVar(&o.AuthMount, "auth-mount", "", "the auth method of the login (default "+openbao.DefaultAuthMount+")")
	purposes := fs.String("purposes", "", "the JSON file of the purposes the host declares (required)")
	return func() (openbao.Options, error) {
		if o.Address == "" || *purposes == "" || fs.NArg() != 0 {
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
	if !openbao.BringsKeyMaterial(decls) {
		return true
	}
	onSwapLoss(func(reason error) {
		_, _ = fmt.Fprintln(stderr, "openbao: swap found while running without a memory lock, stopping:", reason)
		stop()
	})
	r, err := hardenProcess(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "openbao:", err)
		return false
	}
	_, _ = fmt.Fprintln(stderr, "openbao: process hardened:", r)
	return true
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("openbao serve", flag.ContinueOnError)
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
		_, _ = fmt.Fprintln(stderr, "openbao serve:", err)
		return 2
	}
	cfg, err := guard.Config(*socket)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "openbao serve:", err)
		return 2
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Before the first request: from then on a token and key material are in the process.
	if !hardened(opts.Purposes, accepts, stop, stderr) {
		return 1
	}
	host := openbao.Host{Serve: func(ctx context.Context, path string, h http.Handler) error {
		return atoomsocket.Serve(ctx, cfg, path, h)
	}}
	if err := openbao.Run(ctx, opts, host); err != nil {
		_, _ = fmt.Fprintln(stderr, "openbao:", err)
		return 1
	}
	return 0
}

func check(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("openbao check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	options := driverFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	opts, err := options()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "openbao check:", err)
		return 2
	}
	svc, err := openbao.New(opts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "openbao:", err)
		return 2
	}
	// It reads the keys and never a value, so it holds no key material and does not harden.
	if err := svc.Check(ctx); err != nil {
		_, _ = fmt.Fprintln(stderr, "openbao:", err)
		return 1
	}
	return 0
}
