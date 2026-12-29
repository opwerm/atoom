# otel

**Nothing leaves the machine unless an address is set.** This module connects the official [OpenTelemetry](https://opentelemetry.io/) libraries to a program: a main calls `otel.Run` around its serving, or `otel.Start` once, at its start. With an address in the standard variables, logs and metrics are sent to it over OTLP, and traces when they are switched on. Without one, no exporter is made and no connection is opened.

| | |
| --- | --- |
| Go module | `atoom.id/otel` (requires the OpenTelemetry SDK, its OTLP/HTTP exporters and Prometheus reader, and ConnectRPC) |
| Who takes it | a main, or a host that wants the same. No library package of atoom imports it: a driver module with a main of its own requires it for that main alone, never one of the port `key` ([the isolation check](../tools/isolation), `just check-telemetry`) |
| Library | `Run(ctx, Options, MetricsListener, stderr, serve)`, `Options.Register`, `Start(ctx, Options)`, `Telemetry.Logger`, `MeterProvider`, `TracerProvider`, `MetricsHandler`, `Shutdown`; `FastBuckets`, `ModelBuckets` |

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

- A field is sent only when its name is in [the list](testdata/fields.txt) ([`fields.go`](fields.go); a test holds the two together).
- Its value is a number, a bool, a duration or a time. A string is sent only when it has the shape the list gives the field: a word of a closed list, a procedure of a port, a release version, a duration or an RFC 3339 time.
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

## Installation shapes

| Shape | Here |
| --- | --- |
| One machine, boards, containers | as above. A process that [hardens itself](../common/README.md) starts: `harden.Process` hides the debug pages that the libraries register |
| AWS Lambda | starts, but nothing sends at the end of an invocation: what is waiting goes at the next interval, when the environment runs again, or with `Shutdown`, for which Lambda gives an extension little time. No scraper reaches `--metrics` there. Not tested |

**Build with `-tags grpcnotrace`**, as every released Go program of atoom is (`just release-check-table` holds that none links the package). The exporter of traces brings gRPC. Without the tag, gRPC's `golang.org/x/net/trace` puts `/debug/requests` and `/debug/events` on `http.DefaultServeMux` (`harden.Process` hides them), and the executable is some megabytes larger.

A program that holds opened keys and is atoom's own does not take this module.
