// Package atoomaws is the program atoom-aws: the AWS drivers of atoom in one process, each instance on its own UNIX socket or network
// listener, as one configuration file says (record 0072). The drivers are libraries of their own; this package reads the file, makes
// each one and serves it, and nothing more. No library requires it.
//
//	atoom-aws serve        --config FILE [--allow-memory-read-by-same-user]
//	atoom-aws check        --config FILE
//	atoom-aws ready        --config FILE
//	atoom-aws probe        --config FILE --instance NAME [--name DOCUMENT]
//	atoom-aws create-table --config FILE --instance NAME
//	atoom-aws version      (also --version)
//
// The exit status is 0 on success, 1 on a failure, 2 on a usage error or a configuration that is refused, 3 when probe finds a
// document that cannot be served, and 70 when swap appears under a process that holds key material (common/harden).
package atoomaws

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"atoom.id/common/harden"
	"atoom.id/common/place"
	"atoom.id/socket"
)

// What the tests stand in for.
var (
	// hardenProcess and onSwapLoss are the process hardening of records 0049 and 0055: the test binary must not be closed to dumps or
	// locked in memory.
	hardenProcess = harden.ProcessWith
	onSwapLoss    = harden.OnSwapLoss
	// loadAWS is the SDK's default configuration.
	loadAWS = config.LoadDefaultConfig
	// serveBound serves a bound listener.
	serveBound = func(ctx context.Context, b *socket.Bound, path string, h http.Handler) error {
		return b.Serve(ctx, path, h)
	}
)

const usage = "usage: atoom-aws serve|check|ready|probe|create-table|version --config FILE"

// Run is the program given its arguments; it returns its exit status. version is what `version` prints, and ready is called once
// every listener of `serve` is bound (socket.LambdaProgramMain).
func Run(args []string, version string, stdout, stderr io.Writer, ready func()) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	case "serve", "check", "ready", "probe", "create-table":
		return command(args[0], args[1:], stdout, stderr, ready)
	default:
		_, _ = fmt.Fprintf(stderr, "atoom-aws: unknown command %q\n%s\n", args[0], usage)
		return 2
	}
}

func command(name string, args []string, stdout, stderr io.Writer, ready func()) int {
	fs := flag.NewFlagSet("atoom-aws "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "the configuration file (required)")
	var target, document string
	if name == "probe" || name == "create-table" {
		fs.StringVar(&target, "instance", "", "the name of the instance (required)")
	}
	accepts := harden.Options{Place: place.Here()}
	if name == "serve" {
		accepts.Register(fs)
	}
	if name == "probe" {
		fs.StringVar(&document, "name", "", "the document to read, for a source")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	named := name == "probe" || name == "create-table"
	if *path == "" || (named && target == "") || fs.NArg() != 0 {
		needs := "--config is"
		if named {
			needs = "--config and --instance are"
		}
		_, _ = fmt.Fprintf(stderr, "atoom-aws %s: %s required\n", name, needs)
		return 2
	}
	c, err := loadConfig(*path)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "atoom-aws %s: %v\n", name, err)
		return 2
	}
	switch name {
	case "check":
		if err := checkUnitName(*path); err != nil {
			_, _ = fmt.Fprintln(stderr, "atoom-aws check:", err)
			return 2
		}
		_, _ = fmt.Fprintf(stdout, "configuration ok: %d instance(s)\n", len(c.Drivers))
		return 0
	case "ready":
		return readiness(c, stderr)
	case "serve":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serve(ctx, stop, c, accepts, stderr, ready)
	default:
		return onInstance(name, c, target, document, stdout, stderr)
	}
}

// harden hardens the process when one of the instances brings key material into it (records 0049 and 0055). It runs before any AWS
// configuration is read. stop ends the serving when swap appears; the process then exits with harden.ExitCodeSwapLoss.
func hardenFor(instances []instance, accepts harden.Options, stop func(), stderr io.Writer) bool {
	material := false
	for _, in := range instances {
		material = material || in.load.material
	}
	if !material {
		return true
	}
	// Registered before Process, so that no window is open without it.
	onSwapLoss(func(reason error) {
		_, _ = fmt.Fprintln(stderr, "atoom-aws: swap found while running without a memory lock, stopping:", reason)
		stop()
	})
	r, err := hardenProcess(accepts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "atoom-aws:", err)
		return false
	}
	_, _ = fmt.Fprintln(stderr, "atoom-aws: process hardened:", r)
	return true
}

// awsConfig is the AWS configuration of one instance: the SDK's default chain, with the region, the endpoint of the driver's service
// and the role of the instance.
func awsConfig(ctx context.Context, in *instance) (aws.Config, error) {
	var opts []func(*config.LoadOptions) error
	if in.Region != "" {
		opts = append(opts, config.WithRegion(in.Region))
	}
	if in.STSEndpoint != "" {
		opts = append(opts, pinSTSOfTheChain(in.STSEndpoint)...)
	}
	cfg, err := loadAWS(ctx, opts...)
	if err != nil {
		return aws.Config{}, err
	}
	// Before anything is made from cfg: what it would take from outside the settings file.
	if in.Endpoint == "" {
		if err := refuseOverride(cfg, in.aws, "endpoint"); err != nil {
			return aws.Config{}, err
		}
	}
	if in.STSEndpoint == "" && callsSTS(in, cfg) {
		if err := refuseOverride(cfg, stsService, "stsEndpoint"); err != nil {
			return aws.Config{}, err
		}
	}
	if in.AssumeRole != "" {
		// The role is assumed with the process's own credentials, at the first call, and renewed by the SDK. The endpoint of the
		// instance is its driver's service; that of STS is stsEndpoint.
		var at []func(*sts.Options)
		if in.STSEndpoint != "" {
			at = append(at, atSTS(in.STSEndpoint))
		}
		provider := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg, at...), in.AssumeRole, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = sessionPrefix + in.Name
			if in.ExternalID != "" {
				o.ExternalID = aws.String(in.ExternalID)
			}
		})
		cfg.Credentials = aws.NewCredentialsCache(provider)
	}
	if in.Endpoint != "" {
		pinEndpoint(&cfg, in.Endpoint)
	}
	return cfg, nil
}

// server is one instance that is ready to serve.
type server struct {
	in    *instance
	bound *socket.Bound
	path  string
	h     http.Handler
}

// serve makes every driver, binds every listener and only then serves; a failure of any ends them all.
func serve(ctx context.Context, stop context.CancelFunc, c *file, accepts harden.Options, stderr io.Writer, ready func()) int {
	if !hardenFor(c.Drivers, accepts, stop, stderr) {
		return 1
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	servers := make([]server, 0, len(c.Drivers))
	defer func() {
		for _, s := range servers {
			_ = s.bound.Close()
		}
	}()
	for i := range c.Drivers {
		in := &c.Drivers[i]
		s, err := open(ctx, in)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "atoom-aws: %s: %v\n", in.Name, err)
			return statusOf(err)
		}
		servers = append(servers, s)
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed bool
	)
	for _, s := range servers {
		slog.Default().Info("instance listening", "instance", s.in.Name, "driver", s.in.Driver, "address", s.bound.Addr().String())
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := serveBound(ctx, s.bound, s.path, s.h)
			if err != nil || ctx.Err() == nil {
				// A listener that stops while the program runs stops the program: a supervisor starts it again.
				mu.Lock()
				failed = true
				mu.Unlock()
				_, _ = fmt.Fprintf(stderr, "atoom-aws: %s: the listener stopped: %v\n", s.in.Name, err)
				cancel()
			}
		}()
	}
	ready()
	wg.Wait()
	if failed {
		return 1
	}
	return 0
}

// statusOf is the exit status of an instance that could not be made: 2 for a configuration that is refused, which no restart mends.
func statusOf(err error) int {
	if errors.Is(err, errEndpointOverride) {
		return 2
	}
	return 1
}

// open makes the driver of an instance and binds its listener.
func open(ctx context.Context, in *instance) (server, error) {
	cfg, err := awsConfig(ctx, in)
	if err != nil {
		return server{}, fmt.Errorf("the AWS configuration: %w", err)
	}
	log := slog.Default().With("instance", in.Name)
	svc, err := in.load.open(ctx, cfg, log)
	if err != nil {
		return server{}, err
	}
	path, h := svc.Handler()
	if in.load.deletes {
		d, ok := svc.(deleter)
		if !ok {
			return server{}, errors.New("the driver has no delete service")
		}
		mux := http.NewServeMux()
		mux.Handle(path, h)
		mux.Handle(d.DeleteHandler())
		path, h = "/", mux
	}
	bound, err := bind(ctx, in, log)
	if err != nil {
		return server{}, err
	}
	return server{in: in, bound: bound, path: path, h: h}, nil
}

func bind(ctx context.Context, in *instance, log *slog.Logger) (*socket.Bound, error) {
	if in.Listen == nil {
		cfg := in.unix
		cfg.Logger, cfg.ReadMaxBytes = log, in.load.readMax
		return socket.Listen(cfg)
	}
	cfg, err := in.tlsConfig(ctx)
	if err != nil {
		return nil, err
	}
	admitted := map[string]bool{}
	for _, a := range in.Listen.Allow {
		admitted[a] = true
	}
	cfg.Allow = socket.AllowCaller(func(c socket.Caller, _ string) string {
		if c.Kind == socket.CallerWorkload && admitted[c.Workload.String()] {
			return ""
		}
		return socket.ReasonCaller
	})
	cfg.Logger, cfg.ReadMaxBytes = log, in.load.readMax
	return socket.ListenTLS(cfg)
}

// readiness connects to every listener, and calls nothing.
func readiness(c *file, stderr io.Writer) int {
	code := 0
	for _, in := range c.Drivers {
		network, address := "unix", in.Socket
		if in.Listen != nil {
			host, port, err := net.SplitHostPort(in.Listen.Address)
			if err != nil {
				return 2
			}
			if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
				host = "localhost"
			}
			network, address = "tcp", net.JoinHostPort(host, port)
		}
		conn, err := net.DialTimeout(network, address, 2*time.Second)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "atoom-aws ready: %s: %v\n", in.Name, err)
			code = 1
			continue
		}
		_ = conn.Close()
	}
	return code
}

// onInstance runs a command that asks AWS about one instance.
func onInstance(name string, c *file, target, document string, stdout, stderr io.Writer) int {
	var in *instance
	for i := range c.Drivers {
		if c.Drivers[i].Name == target {
			in = &c.Drivers[i]
		}
	}
	fail := func(code int, format string, args ...any) int {
		_, _ = fmt.Fprintf(stderr, "atoom-aws "+name+": "+format+"\n", args...)
		return code
	}
	if in == nil {
		return fail(2, "there is no instance %q", target)
	}
	switch {
	case name == "create-table" && in.load.createTable == nil:
		return fail(2, "%s: the driver %s has no table", in.Name, in.Driver)
	case name == "probe" && in.load.probe == nil:
		return fail(2, "%s: the driver %s has nothing to probe", in.Name, in.Driver)
	case name == "probe" && in.load.needsName != (document != ""):
		return fail(2, "%s: --name is the document to read, for a source and for no other driver", in.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := awsConfig(ctx, in)
	if err != nil {
		return fail(statusOf(err), "the AWS configuration: %v", err)
	}
	if name == "create-table" {
		if err := in.load.createTable(ctx, cfg); err != nil {
			return fail(1, "%s: %v", in.Name, err)
		}
		return 0
	}
	report, err := in.load.probe(ctx, cfg, document)
	if err != nil {
		// A document that cannot be served is a refusal, not a crash: a status of its own, so that a script tells it from a failure.
		code := 1
		if in.load.needsName {
			code = 3
		}
		return fail(code, "%s: %v", in.Name, err)
	}
	_, _ = fmt.Fprintf(stdout, "%s: %s\n", in.Name, report)
	return 0
}
