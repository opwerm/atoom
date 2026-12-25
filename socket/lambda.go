package socket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The Lambda extension mode of a thin main (record 0038). A Lambda function's layer puts the executable at /opt/extensions/atoom-<id>, and
// Lambda starts it there with no argument and the address of the Extensions API in AWS_LAMBDA_RUNTIME_API. The program then:
//
//   - takes the flags it serves with from the environment variable ATOOM_<ID>_ARGS, a JSON array of strings (the id in capitals, its
//     dashes turned into underscores: ATOOM_KEY_AWSKMS_ARGS), and serves on /tmp/atoom/<id>.sock unless the array names --socket;
//   - registers with the Extensions API for the SHUTDOWN event once its socket answers, so that the function's runtime starts after the
//     driver is ready;
//   - waits for the next event, and on SHUTDOWN stops as on SIGTERM.
//
// The switch is the Extensions API itself: a program started with arguments, or without AWS_LAMBDA_RUNTIME_API, runs as it always did.
// Nothing here knows a function, an account or a region (record 0021).

// LambdaRuntimeAPIEnv is the environment variable in which Lambda gives an extension the address (host:port) of its APIs.
const LambdaRuntimeAPIEnv = "AWS_LAMBDA_RUNTIME_API"

// LambdaSocketDir is the directory of the default socket of an extension: /tmp is the one writable directory of a Lambda function,
// shared by the function and its extensions.
const LambdaSocketDir = "/tmp/atoom"

// lambdaPoll is how often an extension tries its socket before it registers.
const lambdaPoll = 20 * time.Millisecond

// LambdaArgsEnv is the name of the environment variable that holds the flags of the extension atoom-<id>: ATOOM_<ID>_ARGS.
func LambdaArgsEnv(id string) string {
	return "ATOOM_" + strings.ToUpper(strings.ReplaceAll(id, "-", "_")) + "_ARGS"
}

// LambdaExtensionArgs reads the flags of the extension atoom-<id> from ATOOM_<ID>_ARGS (unset or empty is no flag) and adds
// --socket /tmp/atoom/<id>.sock when they name no socket. It returns the flags and the socket they serve on.
func LambdaExtensionArgs(id string, getenv func(string) string) ([]string, string, error) {
	args, err := lambdaArgs(id, getenv)
	if err != nil {
		return nil, "", err
	}
	if path, ok := socketFlag(args); ok {
		if path == "" {
			return nil, "", fmt.Errorf("%s names --socket without a path", LambdaArgsEnv(id))
		}
		return args, path, nil
	}
	path := filepath.Join(LambdaSocketDir, id+".sock")
	return append(args, "--socket", path), path, nil
}

// lambdaArgs is the JSON array of ATOOM_<ID>_ARGS, as it is.
func lambdaArgs(id string, getenv func(string) string) ([]string, error) {
	var args []string
	if raw := strings.TrimSpace(getenv(LambdaArgsEnv(id))); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return nil, fmt.Errorf("%s is not a JSON array of strings", LambdaArgsEnv(id))
		}
	}
	return args, nil
}

// socketFlag finds --socket (or -socket, as Go's flag package also reads it) in args, with its value.
func socketFlag(args []string) (string, bool) {
	for i, a := range args {
		name, value, eq := strings.Cut(a, "=")
		if name != "--socket" && name != "-socket" {
			continue
		}
		if eq {
			return value, true
		}
		if i+1 < len(args) {
			return args[i+1], true
		}
		return "", true
	}
	return "", false
}

// LambdaMain runs a thin main. argv is the whole command line (os.Args); command is put before the flags of an extension (the
// subcommand that serves, "serve" in every Go thin main); run is the thin main given its arguments, returning its exit status. Started
// with arguments, or with no Extensions API, it is run(argv[1:]). Started by Lambda as an extension, it is run(command + the flags of
// ATOOM_<ID>_ARGS), while the extension registers once the socket answers and stops the program on SHUTDOWN.
func LambdaMain(argv, command []string, stderr io.Writer, run func(args []string) int) int {
	api := os.Getenv(LambdaRuntimeAPIEnv)
	if len(argv) != 1 || api == "" {
		return run(argv[1:])
	}
	name, id, ok := extensionName(argv[0], stderr)
	if !ok {
		return 2
	}
	args, path, err := LambdaExtensionArgs(id, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	if filepath.Dir(path) == LambdaSocketDir && !makeSocketDir(name, stderr) {
		return 1
	}
	return runExtension(api, name, stderr, func(ctx context.Context) error { return waitSocket(ctx, path) }, func() int {
		return run(append(append([]string{}, command...), args...))
	})
}

// LambdaProgramMain is LambdaMain for a program that makes its own listeners, as its configuration says: no --socket is added to the
// flags of ATOOM_<ID>_ARGS, and the program says itself when it is ready. run is the program given its arguments and ready, which it
// calls once every listener is bound (a second call does nothing); it returns its exit status. Started with arguments, or with no
// Extensions API, it is run(argv[1:], ready) with a ready that does nothing. Started by Lambda as an extension, the extension registers
// when ready is called, and stops the program on SHUTDOWN; /tmp/atoom is made for its sockets before it runs.
func LambdaProgramMain(argv, command []string, stderr io.Writer, run func(args []string, ready func()) int) int {
	api := os.Getenv(LambdaRuntimeAPIEnv)
	if len(argv) != 1 || api == "" {
		return run(argv[1:], func() {})
	}
	name, id, ok := extensionName(argv[0], stderr)
	if !ok {
		return 2
	}
	args, err := lambdaArgs(id, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	if !makeSocketDir(name, stderr) {
		return 1
	}
	ready := make(chan struct{})
	var once sync.Once
	wait := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ready:
			return nil
		}
	}
	return runExtension(api, name, stderr, wait, func() int {
		return run(append(append([]string{}, command...), args...), func() { once.Do(func() { close(ready) }) })
	})
}

// extensionName splits the name of the executable into itself and the id after "atoom-".
func extensionName(argv0 string, stderr io.Writer) (name, id string, ok bool) {
	name = filepath.Base(argv0)
	id, ok = strings.CutPrefix(name, "atoom-")
	if !ok || id == "" {
		_, _ = fmt.Fprintf(stderr, "%s: a Lambda extension is named atoom-<id>\n", name)
		return name, "", false
	}
	return name, id, true
}

func makeSocketDir(name string, stderr io.Writer) bool {
	if err := os.MkdirAll(LambdaSocketDir, 0o700); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %s: %v\n", name, LambdaSocketDir, err)
		return false
	}
	return true
}

// runExtension runs the program beside the extension's side of the API, which registers once wait returns.
func runExtension(api, name string, stderr io.Writer, wait func(context.Context) error, program func() int) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := make(chan error, 1)
	go func() {
		err := extensionLoop(ctx, api, name, wait, terminate)
		if err != nil && ctx.Err() == nil {
			failed <- err
			// The extension cannot go on: the program stops as on SHUTDOWN, and exits with a failure below.
			terminate()
		}
	}()
	code := program()
	select {
	case err := <-failed:
		_, _ = fmt.Fprintf(stderr, "%s: the Lambda extension: %v\n", name, err)
		if code == 0 {
			code = 1
		}
	default:
	}
	return code
}

// terminate sends SIGTERM to this process: a thin main stops on it, and shuts its socket down as it does under systemd.
func terminate() {
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		_ = p.Signal(syscall.SIGTERM)
	}
}

// RunLambdaExtension is the extension's side of the Extensions API at api (host:port): it waits until the socket at path answers,
// registers as name for the SHUTDOWN event, and waits for the next event; on SHUTDOWN it calls stop and returns nil. It returns an
// error when the API refuses or cannot be reached, and ctx's error when ctx ends first.
func RunLambdaExtension(ctx context.Context, api, name, path string, stop func()) error {
	return extensionLoop(ctx, api, name, func(ctx context.Context) error { return waitSocket(ctx, path) }, stop)
}

// waitSocket returns once the socket at path answers.
func waitSocket(ctx context.Context, path string) error {
	for {
		c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
		if err == nil {
			_ = c.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lambdaPoll):
		}
	}
}

func extensionLoop(ctx context.Context, api, name string, wait func(context.Context) error, stop func()) error {
	if err := wait(ctx); err != nil {
		return err
	}
	base := "http://" + api + "/2020-01-01/extension"
	// No timeout: the next event comes when Lambda shuts the environment down, which may be hours away, and the process is frozen
	// between invocations.
	client := &http.Client{}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/register", bytes.NewReader([]byte(`{"events":["SHUTDOWN"]}`))) //nolint:gosec // Lambda's own Extensions API, at the address Lambda gives
	if err != nil {
		return err
	}
	req.Header.Set("Lambda-Extension-Name", name)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req) //nolint:gosec // Lambda's own Extensions API, at the address Lambda gives
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("register: %s", resp.Status)
	}
	ext := resp.Header.Get("Lambda-Extension-Identifier")
	if ext == "" {
		return errors.New("register: no Lambda-Extension-Identifier")
	}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/event/next", nil) //nolint:gosec // Lambda's own Extensions API, at the address Lambda gives
		if err != nil {
			return err
		}
		req.Header.Set("Lambda-Extension-Identifier", ext)
		resp, err := client.Do(req) //nolint:gosec // Lambda's own Extensions API, at the address Lambda gives
		if err != nil {
			return fmt.Errorf("next: %w", err)
		}
		var event struct {
			EventType string `json:"eventType"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&event)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("next: %s", resp.Status)
		}
		if err != nil {
			return fmt.Errorf("next: the event: %w", err)
		}
		if event.EventType == "SHUTDOWN" {
			stop()
			return nil
		}
	}
}
