# start

What a program does between its flags and its stop, so that it does not write it again: the Go package `atoom.id/common/start`, and `socket.WaitFor` of `atoom.id/socket`.

| Call | What it does |
| --- | --- |
| `start.MemoryLimit(log) (bytes, source)` | sets Go's memory limit: `GOMEMLIMIT` when it is set; else three quarters of the smallest memory limit of the cgroup and its parents (version 2 and 1); else nothing. It says what it did |
| `start.Wait{Max, Cap, Log}.Do(ctx, what, try, again)` | calls `try` until it succeeds, `again` says not to ask twice, `ctx` ends or `Max` is over. Pauses of 1, 2, 4, 8, then 15 seconds (`Cap`), each with up to a quarter more |
| `start.Temporary(err) string` | the reason why a call may succeed the next time: `unavailable`, `no answer in time`, `connection lost`, `busy`, `locked`; empty for every other error |
| `socket.WaitFor(ctx, path, limit) error` | nil once something listens on the UNIX socket; `socket.ErrNotListening` when the limit is over; `ctx.Err()` when the program is stopping |
| `start.Live()` | answers 200: the process answers |
| `start.Ready(check, log)` | answers 200 when `check` returns nil, else 503; `check` has 2 seconds, and nil is always ready. The answer never says why; the log does, once per change |
| `start.Unit`, `start.HTTP(name, ln, server)` | one listener with its server |
| `start.Run(ctx, grace, units...)` | serves them all; when `ctx` ends or one fails, stops them all at the same time, and returns the first failure |

Every one is a call that the program makes. There is no object that owns `main`, and an import opens and starts nothing.

## The order in main

1. **Flags and settings.** A wrong one ends the program before anything is touched.
2. **Signals:** `signal.NotifyContext`.
3. **Lock the memory**, in a program that holds keys: `harden.Process` of [`atoom.id/common/harden`](../harden/doc.go), before a file is read, a key is opened or the network is reached. This package can be imported before it: it does nothing at import and links no telemetry SDK.
4. **Files and keys.** Telemetry comes here too; a program that uses keys sends none.
5. **Memory limit:** `start.MemoryLimit`.
6. **Wait** for what is not there yet: `start.Wait`, `socket.WaitFor`.
7. **Listeners.** Bind every one (`net.Listen`) before one is served: a port that is taken ends the program with nothing served.
8. **Serve:** `start.Run`.
9. **Stop.** `Run` returns once every `Stop` has returned. Then the program finishes its own background work, then telemetry, then its stores: the order of its `defer` lines.

The whole of it, compiled as a Go example test: [example_test.go](example_test.go).

```go
ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer stop()
context.AfterFunc(ctx, stop) // a second signal ends the program

if _, err := harden.Process(); err != nil { // a program that holds keys
	return err
}
// read files, open keys
start.MemoryLimit(nil)

wait := start.Wait{Max: 2 * time.Minute}
if err := wait.Do(ctx, "the database", connectDatabase, start.Temporary); err != nil {
	if ctx.Err() != nil {
		return nil // told to stop during the start
	}
	return err
}

public, err := net.Listen("tcp", listenAt)
if err != nil {
	return err
}
err = start.Run(ctx, 10*time.Second,
	start.HTTP("public", public, &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}))
if errors.Is(err, start.ErrStopUnfinished) {
	slog.Default().Warn("stopped with work still open", "error", err.Error())
	return nil // exit code 0
}
return err
```

## What to know

- **`MemoryLimit` starts at `/proc/self/cgroup`:** when that file cannot be read, no limit is found, also when the mount has one.
- **`Max` says when an attempt may begin.** It never cuts one off, so a start takes up to `Max` and the time of the last attempt. A `try` that can hang sets a limit of its own on the context.
- **The text of the other side stays out.** `what` and the reason are the program's words, and no line of `Wait` and no final error of it holds the error of `try`. `errors.Is` still finds it.
- **An error that `again` answers with nothing is returned as it is,** with its own text, and so is an `again` that is nil: then there is one attempt.
- **The check of `Ready` answers in its own words:** its error's text goes into the log. It heeds its context: a check that does not holds the probe open.
- **`Temporary` reads Connect errors and deadlines.** For a database or another client, pass a function of your own as `again`. [`key/sealed`](../../key/sealed) has a longer list, for a program that only opens keys.
- **`connection lost` is every `unavailable` that the client made itself,** so also a TLS handshake that fails (a wrong certificate authority too) and an HTTP 429, 502, 503 or 504 of a proxy with no Connect error in it. A reset connection and a broken pipe are `connection lost` too, although Connect gives them the code `canceled`, also in the middle of an answer. A connection that is closed, not reset, in the middle of an answer can be `unknown`, which is not temporary.
- **A setting that is wrong can read as `connection lost`:** a URL with no scheme does, and so does a wrong certificate authority, and `Wait` then tries until `Max`.
- **`locked` can last for years** when it comes from the large-file port, where it is a file that a retention rule holds.
- **The store drivers of atoom (DynamoDB, PostgreSQL) answer `unavailable` also for a denied access or a missing table,** so that `Temporary` then waits the whole `Max` for something no wait repairs. Their journal says what it was.
- **Nothing answers the health paths while `Wait` waits,** as no listener is served yet: a liveness probe must allow for `Max`.
- **`Ready` is for the inside only:** do not put a health path where the public reaches it, as every request runs the check.
- **After the limit of `socket.WaitFor`** a program may go on, and let its one call say what is wrong. It asks `errors.Is(err, socket.ErrNotListening)`.
- **`Run` cuts nothing off.** Each `Stop` gets a context that ends after `grace`, and decides what to do then. `HTTP` calls `Shutdown` only: a handler that still runs then ends with the process. A long-lived stream of your own is yours to end.
- **A stop that did not finish is not a failed unit.** When a `Stop` returns after its context ended, with `context.DeadlineExceeded` (or the `os.ErrDeadlineExceeded` of a connection) and nothing joined to it, and nothing else failed, the error of `Run` answers to `errors.Is(err, start.ErrStopUnfinished)`. A program that restarts with one slow request still open logs it and ends with exit code 0. A `Stop` that fails by a shorter time limit of its own is a failure. A unit that is itself a `Run`, and says that a stop of its own did not finish, counts the same way.
- **A `grace` under about 6 seconds often gives `ErrStopUnfinished`,** because `http.Server` holds a connection that sent nothing for 5 seconds.
- **The first failure is returned,** and each later one is logged to `slog.Default()` with the name of its unit.
- **A `Serve` that does not end.** `Run` returns once every `Stop` and every `Serve` has returned. A `Serve` whose `Stop` returned an error is the exception: it is waited for one second after the last `Stop` returned, and then left running, to end with the process. A `Stop` that never returns holds `Run`.
- **A `Unit` of your own:** `Stop` may be called before `Serve` has begun, and `Serve` then returns at once. After its `Stop`, `Serve` returns nil or `http.ErrServerClosed`; any other error is a failure, also one that is joined to `http.ErrServerClosed`. A unit with no `Serve` or no `Stop` is an error before anything is served.

## A second signal

`signal.NotifyContext` goes on catching its signals after the first, so a second `SIGTERM` during a drain is ignored. `context.AfterFunc(ctx, stop)` gives them back to the system as soon as the context ends, and the next one ends the process. A test runs both in a child process ([signal_test.go](signal_test.go)).

## AWS Lambda

- **Wait:** `Max` 0, one try. A cold start has seconds, and the platform starts the function again.
- **`Run`, `Live` and `Ready`** work as anywhere else, for a web server behind an adapter. A function that has no listener calls none of them.
- **Signals:** in the extension mode of a thin main (`socket.LambdaMain`), a `SHUTDOWN` of Lambda sends the process a `SIGTERM`, and the program stops as on that signal ([record 0038](../../docs/decisions/0038-how-a-driver-runs-as-a-lambda-extension.md)).

## Test cases

| Case | What happens |
| --- | --- |
| A dependency is away at the start | `Wait` tries again; at `Max` it returns one error |
| A dependency refuses (a wrong key, no right) | one try, its error at once |
| A call that hangs | the limit that `try` set ends it; `Max` does not |
| A stop during the start | `Wait.Do` and `socket.WaitFor` return `context.Canceled`, at once for a `try` that heeds its context |
| A port is taken | the second `net.Listen` fails, before anything is served |
| A listener fails while serving | all are stopped, its error is returned |
| A handler outlasts `grace` | it is not cut off; `Run` returns `ErrStopUnfinished`, which wraps the deadline of its stop |
| A second signal during the drain | ignored, or the end of the process with the one line above |
| `GOMEMLIMIT` is set, also to a small value | it wins |
| A smaller limit on a parent cgroup | the smallest counts |

## What stays in the program

| What | Why |
| --- | --- |
| Flags and settings, and their names | each program's own interface |
| The signal context | one line |
| The version text, the one error line, exit codes (1 a failure, 2 a wrong setting) | about ten lines |
| Telemetry switches and metric names | [`atoom.id/otel`](../../otel/README.md) has the rest |
| HTTP time limits and sizes | they differ by what a listener does |
| Which keys to open at the start, and what a refusal means | the program's own |
