# otel

**Nothing leaves the machine unless an address is set.** This library connects the official [OpenTelemetry](https://opentelemetry.io/) libraries to a program: a main calls it once, at its start. With an address in the standard variables, logs and metrics are sent to it over OTLP, and traces when they are switched on. Without one, no exporter is made and no connection is opened. It is one library in Go and in Rust, with the same names; this page says what Go does, and [In Rust](#in-rust) what differs.

| | |
| --- | --- |
| Go module | `atoom.id/otel` (requires the OpenTelemetry SDK, its OTLP/HTTP exporters and Prometheus reader, and ConnectRPC) |
| Rust crate | `atoom-otel`, the library `atoom_otel` (the same libraries for Rust, on `atoom-socket`). Not published |
| Who takes it | a main, or a host that wants the same. No library of atoom takes it: a driver with a main of its own requires it for that main alone, never one of the port `key` ([the isolation check](../tools/isolation), `just check-telemetry`) |
| Library (Go) | `Run(ctx, Options, MetricsListener, stderr, serve)`, `Options.Register`, `Start(ctx, Options)`, `Telemetry.Logger`, `MeterProvider`, `TracerProvider`, `MetricsHandler`, `Shutdown`; `Ports`; `FastBuckets`, `ModelBuckets` |
| Library (Rust) | `run(options, &Args, serve)`, `Args`, `start(&Options)`, `start_with`, `Telemetry::log_layer`, `meter_provider`, `tracer_provider`, `metrics_text`, `shutdown`; `Ports`; `FAST_BUCKETS`, `MODEL_BUCKETS` |

A thin main of atoom does it with `Run`, as [`embed/openai`](../embed/openai/cmd/openai/main.go) does:

```go
options := otel.Options{Service: "atoom-embed-openai", Version: v, Ports: &otel.Ports{Serves: []string{embedv1alpha1connect.EmbedServiceName}}}
var metrics socket.Metrics // --metrics host:port|unix:/path, of atoom.id/socket
metrics.Register(fs)
options.Register(fs) // --otel-allow-plain-http
// ... parse the flags, close the memory of the process (common/nodump)
return otel.Run(ctx, options, &metrics, os.Stderr, func(ctx context.Context) int {
	// Make the driver here: it then takes the logger that sends.
	return serve(ctx)
})
```

`Run` starts, keeps the log on stderr in the form it has without telemetry, makes the logger of the telemetry the default of `log/slog` where logs are sent, listens for the metrics, runs `serve` and shuts down after it. A host that does more calls `Start` itself:

```go
t, err := otel.Start(ctx, otel.Options{Service: "atoom-embed-openai", Version: v, Stderr: handler, Getenv: os.Getenv})
if err != nil {
	return err // a setting is wrong; the error names the variable and never its value
}
slog.SetDefault(t.Logger()) // stderr always, and the collector where an address is set
defer t.Shutdown(ctx)
```

**Not released.**

## Settings

The standard variables. An empty variable is not set.

| Variable | Here |
| --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, and `..._LOGS_ENDPOINT`, `..._METRICS_ENDPOINT`, `..._TRACES_ENDPOINT` | where to send. The base address gets `/v1/logs`, `/v1/metrics`, `/v1/traces`; that of a signal is used as it is. `http` or `https` with a host, without user, password, query or fragment, else the program does not start |
| `OTEL_LOGS_EXPORTER`, `OTEL_METRICS_EXPORTER` | `otlp` (the default) or `none`: logs and metrics are on where there is an address |
| `OTEL_TRACES_EXPORTER` | **traces are off unless this is `otlp`** and there is an address. The specification makes `otlp` the default; atoom does not |
| `OTEL_SDK_DISABLED` | `true` switches all off, the reading of metrics too |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, and per signal | only `http/protobuf`; no other protocol is built in |
| `..._TIMEOUT`, `..._CERTIFICATE`, `..._CLIENT_CERTIFICATE`, `..._CLIENT_KEY`, and per signal | the time limit of one request (10 s without it) and the certificate files. This module reads them, because its own HTTP client replaces the library's |
| `..._HEADERS`, `..._COMPRESSION`, `OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_BLRP_*`, `OTEL_BSP_*`, `OTEL_TRACES_SAMPLER` | read by the libraries, from the environment of the process (not through `Options.Getenv`) |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | replace and add to what the program says about itself. No host name and no process id is sent unless these name one |

## The connection

The HTTP client is this module's own. It follows no redirect, it takes no proxy from the environment, and one request takes 10 seconds at most unless `..._TIMEOUT` says otherwise.

**Plain `http` goes to loopback alone.** A collector in a cluster is often reached without TLS at a name of the cluster. A main that wants that sets `Options.AllowPlainHTTP`, from the flag `--otel-allow-plain-http` (`Options.Register`), as `--allow-plain-http` of [`embed/openai`](../embed/openai/README.md) does for its model server. What is sent, the headers included, is then in clear on the network. It is a flag of the program and not a variable, so that an inherited environment cannot switch it on.

## The calls of the ports

`Options.Ports` connects the hook of the ports ([`atoom.id/common/observe`](../common/README.md)), for the whole process; without it no call is seen. It is an option of `Start` and not a call of its own, so that its list is checked with the settings and `Shutdown` takes the hook out. It is connected only when metrics are collected or traces are on.

```go
Ports: &otel.Ports{Serves: []string{embedv1alpha1connect.EmbedServiceName}}
```

`Serves` and `Calls` name services of atoom or single procedures. `rpc.method` is a procedure of atoom or one named there (at most 256 that are not atoom's), else `other`, so that no caller can make a new series.

| Metric | What |
| --- | --- |
| `rpc.server.call.duration`, `rpc.client.call.duration` | histogram in seconds, by `rpc.method`, `rpc.system.name` (`connectrpc`) and `atoom.outcome` (`ok`, `conflict`, `not_found`, `error`). `ModelBuckets` for embed, rerank, describe, transcribe and convert, `FastBuckets` for the others |
| `atoom.rpc.errors` | calls that failed, by `rpc.method`, `atoom.side` and `error.type`: the reason word of the port, else the code word of Connect |
| `atoom.rpc.active` | calls that run now, by `rpc.method` and `atoom.side` |
| `atoom.rpc.duration.buckets`, `atoom.rpc.duration.count` | **in place of the histogram for the ports that use keys** (`atoom.key.`, `atoom.seal.`, `atoom.token.`): counters, with `le` for the bucket, and no sum, which would give the exact time of one signature |
| `atoom.pinrelease.calls` | the PIN release has this count by `atoom.outcome` (`ok`, `refused`) and nothing else: no duration, no reason, no span |

The counters of the named procedures start at 0 (of the error types: `deadline_exceeded`, `internal`, `resource_exhausted`, `unavailable`, `unknown`). A histogram of the library cannot start at 0. A call of a client's stream that is never read to its end and never closed stays in `atoom.rpc.active`. The library keeps 2,000 series of one metric; a process that serves and calls every key port comes near that for `atoom.rpc.duration.buckets`, which has 44 for each procedure and side.

**Spans**, only when traces are on: one for each call, named as `rpc.method`, with the kind server or client; a failed call has the status Error with the code word and never a text. The ports that use keys have none. **`traceparent`:** a client sends it only for a span that is recorded. A server takes it only when `Ports.TrustTraceparent` says that its listener admits trusted callers alone (a driver in the process of its host does so in any case); else it starts a new trace. `tracestate` and `baggage` are never taken and never sent.

## Logs

Every line goes to `Options.Stderr`, unchanged. A **filtered copy** goes to the collector, at the same level:

- A field is sent only when its name is in [the list](testdata/fields.txt) (tests hold [`fields.go`](fields.go) and [`src/logs.rs`](src/logs.rs) to it).
- Its value is a number, a bool, a duration or a time. A string is sent only when it has the shape the list gives the field: a word of a closed list, the code of a database error (such as `SQLSTATE 23505`), a procedure of a port, a release version, a duration or an RFC 3339 time.
- An error, under any name, is sent as `error.type`: the code word of Connect, or `other`. So is the text under `err`, `error` or `cause`. Never its text.
- A group gives no name of its own; its fields are judged one by one.
- No source file and line. The trace id goes along when the line is logged with the context of a span.
- A line of package `log` (such as `net/http`'s own lines) is not sent: its message is put together from values.

**The message is sent as it is.** At run time nothing tells a constant from a text that was put together, so a program that takes this module logs constant messages. `sloglint` with `static-msg` checks that in this repository; a message that is a variable of constant sentences says so in a `nolint`.

## Metrics

`Options.Prometheus` collects the metrics for reading, with or without an address, and `MetricsHandler` serves them as Prometheus text from a registry of its own, without scope labels. The main decides where it listens; a thin main of atoom has `--metrics` of [`atoom.id/socket`](../socket/README.md): a listener of its own that answers `GET /metrics` without a body and nothing else, without TLS and without a check of the caller, off without the flag. `OTEL_METRICS_EXPORTER=none` stops the sending and not the reading.

A histogram has `FastBuckets` unless the instrument names its own; one that times a model names `ModelBuckets`. Both are in seconds. No smallest and no largest value and no exemplar is read or sent, whatever `OTEL_METRICS_EXEMPLAR_FILTER` says: each is the exact value of one call. A metric keeps the library's limit of 2,000 series.

## Faults and the end

A collector that is away, refuses or never answers makes nothing fail and no call of the program wait: batches and readers work beside it, and a full queue drops. The faults of the libraries are written to stderr, never sent: at most one line a minute, with their kind (`timeout`, `connection`, `certificate`, `canceled`, `dropped`, `other`) and no text, so no address and no header value.

`Shutdown(ctx)` sends what is left, which is how a short job sends at all. It takes the time of `ctx` at most, 5 seconds when `ctx` names none, and it still sends when `ctx` is the context of a signal and is canceled already.

## In Rust

A thin main of atoom does it with `run`, as [`blob/fs`](../blob/fs/src/main.rs) does. It takes the flags `--metrics` (of [`atoom-socket`](../socket/README.md)) and `--otel-allow-plain-http`, sets the subscriber of the process, listens, runs the future of the serving and ends after it:

```rust,ignore
let args = atoom_otel::Args::from_arg_matches(matches)?; // `Args::augment_args` adds the flags to a command
return Ok(atoom_otel::run(options, &args, serve(matches)).await);
```

One test holds every Rust thin main to this: `atoom_otel::testing::Main::check`, behind the feature `testing`, which a main takes as a development dependency alone ([`src/testing.rs`](src/testing.rs)).

A host that does more calls `start` itself:

```rust,ignore
let mut options = atoom_otel::Options::new("atoom-blob-fs");
options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
options.ports = Some(atoom_otel::Ports { serves: vec!["atoom.blob.v1alpha1.BlobService".to_owned()], ..Default::default() });
let telemetry = atoom_otel::start(&options)?; // before the first server; a wrong setting names the variable, never its value
tracing_subscriber::registry()
    .with(tracing_subscriber::fmt::layer().with_writer(std::io::stderr)) // as before
    .with(telemetry.log_layer())
    .init();
// ... serve ...
telemetry.shutdown(None); // or Some(limit); a `Telemetry` that is only dropped sends nothing more
```

The settings, the names, the attributes, the buckets, what `rpc.method` may be, `traceparent` and the limit of the end are as above. Both languages read the list of atoom's procedures from [testdata/procedures.txt](testdata/procedures.txt) and the list of fields from [testdata/fields.txt](testdata/fields.txt). What differs:

- **Logs** are `tracing` events, filtered by what the subscriber of the main lets through. Under `run` that is the level of `RUST_LOG`, for stderr and for what is sent; without it stderr has errors alone (and the faults of the telemetry), and the lines from `INFO` are sent, as in Go. Only events of crates named `atoom_*`, and of those in `Options::targets`, are sent: the lines of other libraries are put together from values. No field of a span is sent.
- **Lines that the collector does not take are dropped.** A batch is tried once; a full queue (2,048, `OTEL_BLRP_MAX_QUEUE_SIZE`) drops at once. stderr has every line. The drop is told in the program's own log, at most one line a minute: `log_lines_lost`, the count since the start, and the kind.
- **Only the durations of calls** get atoom's buckets and no smallest and no largest value. A histogram of the program's own keeps the library's default bounds, and its smallest and largest value.
- **A trace follows the call, not the task.** A call made from a task that a handler spawned starts a new trace. A handler in the process of its host runs within its caller's call.
- **The metrics are a text**, `metrics_text`, not an HTTP handler; the listener takes a function that gives it.
- **The end:** the library itself waits 5 seconds for metrics whatever it is told, so a limit above that sends them once more first, and a thread that still waits at the limit is left to the end of the process.
- The exporters run on a runtime of one thread of their own; TLS is rustls with aws-lc, which `atoom-socket` links already.

## What it costs a program

Measured on 2026-12-29, Linux amd64, Go 1.27.5, the release flags: resident memory at rest, median of three runs, 5 s after the program serves. The address is a stand-in of a collector on loopback, with logs and metrics. "Before" is the same program built before it took this module. [`embed/openai`](../embed/openai/README.md#telemetry) has its own numbers.

| Program | Executable, MiB: before, with it | Memory, MiB: before | no address | an address |
| --- | --- | --- | --- | --- |
| `store/postgres` | 13.3, 17.9 | 13.6 | 17.9 | 21.8 |
| `search/postgres` | 14.0, 18.6 | 14.7 | 20.5 | 22.5 |
| `convert/office` | 9.8, 14.3 | 10.2 | 14.8 | 18.2 |
| `notify/telegram` | 9.6, 14.0 | 11.4 | 16.9 | 19.5 |

**In Rust**, measured on 2026-12-29, Linux amd64, Rust 1.100.1, the release profile for musl (`cargo auditable zigbuild --release`), the same way but with `RUST_LOG=info` and metrics sent every second. The row of `blob/fs` is [its own](../blob/fs/README.md#telemetry), measured 6 s after the start.

| Program | Executable, MiB: before, with it | Memory, MiB: before | no address | an address |
| --- | --- | --- | --- | --- |
| `blob/fs` | 4.6, 10.1 | 3.0 | 5.3 | 6.3 |
| `index/sqlite` | 6.4, 12.0 | 5.4 | 7.4 | 8.4 |
| `store/rqlite` | 6.5, 11.9 | 5.3 | 7.0 | 7.8 |
| `transport/spool` | 4.6, 10.2 | 3.6 | 5.8 | 6.7 |

**A child that reads a file** (`convert/office`, `convert/pdf`) is the same executable. It starts no telemetry and its environment is empty, but what the libraries do when a program loads happens in it too. Peak resident memory of one child, median of five, with the same small file:

| The child of | before | with it |
| --- | --- | --- |
| `convert/office`, a document of five lines | 8.7 MiB | 14.0 MiB |
| `convert/office`, a document of 20,000 lines | 13.1 MiB | 17.9 MiB |
| `convert/pdf`, one page | 54.8 MiB | 57.3 MiB |

A child of `convert/office` then lived 4.7 ms in place of 3.3 ms (mean of 100, three times). At the least `memory_bytes`, 128 MiB, the same files are read before and with it.

**What of it is the program's own memory.** Resident memory counts the pages of the executable too, which the kernel can drop and read again, and how many it maps differs from run to run and machine to machine. The rest is what the program itself holds. Measured on 2026-12-29 with v0.37.0 and with the library, median of three, 5 s after the program serves, metrics sent every second:

| Program | Machine | Resident, MiB: before, no address, an address | Of it its own, MiB |
| --- | --- | --- | --- |
| `embed/openai` (Go) | arm64, a Rockchip RK3588 board, Linux 6.18 | 9.2, 12.9, 17.0 | 1.7, 2.6, 5.2 |
| `embed/openai` (Go) | amd64, Linux 7.0 | 10.2, 14.0, 18.9 | 2.1, 2.9, 6.3 |
| `blob/fs` (Rust) | arm64, the same board | 2.8, 4.2, 5.4 | 0.2, 0.3, 0.8 |
| `blob/fs` (Rust) | amd64, the same machine | 3.9, 7.5, 8.1 | 0.5, 0.5, 1.0 |

## Installation shapes

| Shape | Here |
| --- | --- |
| One machine, boards, containers | as above. A process that [hardens itself](../common/README.md) starts: `harden.Process` hides the debug pages that the libraries register |
| AWS Lambda | starts, but nothing sends at the end of an invocation: what is waiting goes at the next interval, when the environment runs again, or with `Shutdown`, for which Lambda gives an extension little time. No scraper reaches `--metrics` there. Not tested |

**Build with `-tags grpcnotrace`**, as every released Go program of atoom is (`just release-check-table` holds that none links the package). The exporter of traces brings gRPC. Without the tag, gRPC's `golang.org/x/net/trace` puts `/debug/requests` and `/debug/events` on `http.DefaultServeMux` (`harden.Process` hides them), and the executable is some megabytes larger.

A program that holds opened keys and is atoom's own does not take this module.
