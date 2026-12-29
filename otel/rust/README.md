# atoom-otel-rust

**Nothing leaves the machine unless an address is set.** This crate connects the official [OpenTelemetry](https://opentelemetry.io/) libraries to a program: a main calls `atoom_otel::start` once, at its start. With an address in the standard variables, logs and metrics are sent to it over OTLP, and traces when they are switched on. Without one, no exporter and no runtime is made and no connection is opened. It is the Rust twin of the Go module `atoom.id/otel`.

| | |
| --- | --- |
| Crate | `atoom-otel-rust`, the library `atoom_otel` (the OpenTelemetry SDK, its OTLP/HTTP exporters and Prometheus reader, on `atoom-socket`). Not published |
| Who takes it | a main, or a host that wants the same. No library of atoom depends on it |
| Library | `start(&Options)`; `Telemetry::log_layer`, `observe`, `observer`, `meter_provider`, `tracer_provider`, `metrics_text`, `shutdown`; `Ladder` |

```rust,ignore
let mut options = atoom_otel::Options::new("atoom-blob-fs");
options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
let telemetry = atoom_otel::start(&options)?; // a setting is wrong: the error names the variable, never its value
tracing_subscriber::registry()
    .with(tracing_subscriber::fmt::layer().with_writer(std::io::stderr)) // as before
    .with(telemetry.log_layer())
    .init();
telemetry.observe(); // before the first server
// ... serve ...
telemetry.shutdown(std::time::Duration::from_secs(5));
```

**Not released.** No program of atoom calls it yet; [the tests](tests/collector.rs) wire it as a main would.

## Settings

The standard variables. An empty variable is not set.

| Variable | Here |
| --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, and `..._LOGS_ENDPOINT`, `..._METRICS_ENDPOINT`, `..._TRACES_ENDPOINT` | where to send. The base address gets `/v1/logs`, `/v1/metrics`, `/v1/traces`; that of a signal is used as it is. `http` or `https` with a host, without user, password, query or fragment, else the program does not start |
| `OTEL_LOGS_EXPORTER`, `OTEL_METRICS_EXPORTER` | `otlp` (the default) or `none`: logs and metrics are on where there is an address |
| `OTEL_TRACES_EXPORTER` | **traces are off unless this is `otlp`** and there is an address. The specification makes `otlp` the default; atoom does not |
| `OTEL_SDK_DISABLED` | `true` switches all off, the reading of metrics too |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, and per signal | only `http/protobuf`; no other protocol is built in |
| `..._TIMEOUT`, `..._CERTIFICATE`, `..._CLIENT_CERTIFICATE`, `..._CLIENT_KEY`, and per signal | the time limit of one request (10 s without it) and the certificate files. This crate reads them, because its own HTTP client replaces the library's |
| `..._HEADERS`, `..._COMPRESSION` (`gzip`), `OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_BLRP_*`, `OTEL_BSP_*`, `OTEL_TRACES_SAMPLER` | read by the libraries, from the environment of the process (`start_with` does not stand in for them) |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | replace and add to what the program says about itself. No host name and no process id is sent unless these name one |

## The connection

The HTTP client is this crate's own, on a runtime of one thread of its own. It follows no redirect, it takes no proxy from the environment, and one request takes 10 seconds at most unless `..._TIMEOUT` says otherwise.

**`https` works**, with the certificates of the system or the file of `..._CERTIFICATE`, through rustls with aws-lc, which `atoom-socket` links already.

**Plain `http` goes to loopback alone**, checked at the address the name resolves to. A main that reaches a collector of a cluster without TLS sets `Options::allow_plain_http`, from a flag of its own. What is sent, the headers included, is then in clear on the network.

## Logs

The main's own layer writes stderr as before. `log_layer` sends a **filtered copy** to the collector, of the events the subscriber lets through:

- Only events of crates named `atoom_*`, and of those in `Options::targets`. The lines of other libraries are put together from values.
- A field is sent only when its name is in [the list](testdata/fields.txt) (a test holds `src/logs.rs` and the file together).
- Its value is a number, a bool, a duration or a time. A string is sent only when it has the shape the list gives the field: a word of a closed list, a procedure of a port, a release version, a duration or an RFC 3339 time.
- An error, under any name, is sent as `error.type`: the code word of Connect, or `other`. So is the text under `err`, `error` or `cause`. Never its text.
- No field of a span, no source file and no line. The trace id goes along within a span of a call.

**The message is sent as it is.** At run time nothing tells a constant from a text that was put together, so a program that takes this crate logs constant messages. A test holds that for the `tracing::...!` calls of atoom's own sources; a host checks its own.

## Metrics, traces and the calls of the ports

`observe` connects the hook of `atoom-socket` (`atoom_socket::observe`), which sees the calls of servers and clients:

| What | Name |
| --- | --- |
| duration of a call, seconds | `rpc.server.call.duration`, `rpc.client.call.duration`, with `rpc.method`, `rpc.system.name`, `atoom.outcome` |
| failed calls | `atoom.rpc.server.call.errors`, `atoom.rpc.client.call.errors`, with `error.type`: the reason word of the port, else the code word |
| a span, when traces are on | named by the procedure; its status holds the code word and never a text |

**A port that works with keys** (`atoom.key.`, `atoom.seal.`, `atoom.token.`) gets no span and no histogram with a sum: on a quiet machine the difference of two sums is the time of one signature. Its durations are counters, `atoom.rpc.<side>.call.duration.bucket` with `le`, cumulative as the buckets of a histogram. The PIN release is counted by outcome and reason alone (`atoom.rpc.<side>.calls`), with no duration.

The durations have the bounds of `Options::ladder`: `Ladder::Fast` from 1 ms to 5 s, or `Ladder::Model` from 25 ms to 15 min. One program has one ladder. No smallest and no largest value of a call is sent. A metric keeps the library's limit of 2,000 series.

`Options::prometheus` collects the metrics for reading, with or without an address; `metrics_text` gives them as Prometheus text from a registry of its own, without scope labels. The main decides where it answers with it.

No trace context is put on a call or read from one.

## Faults and the end

A collector that is away, refuses or never answers makes nothing fail and no call of the program wait.

**Log lines that the collector does not take are dropped, not kept.** A batch is tried once and is gone when its request fails, at most 10 seconds later (`..._TIMEOUT`). Lines that find the queue full (2,048, `OTEL_BLRP_MAX_QUEUE_SIZE`) are gone at once. stderr has every line. The drop is counted and told in the program's own log, at most one line a minute: `log_lines_lost`, the count since the start, and the kind (`timeout`, `connection`, `certificate`, `refused`, `dropped`, `other`). While the program runs the count of a full queue can be low by what still waits; a job that ends within a minute of a line does not get a second one.

A request of metrics or traces that fails is told the same way, on a line of its own, at most one a minute. No line holds a text of a library, an address or a value, and none is sent to the collector.

`shutdown(limit)` sends what is left. It takes `limit` at most, and never more than 5 seconds, all signals at the same time. The library itself waits 5 seconds for metrics whatever it is told, so a thread that still waits for a collector is left behind: it does not hold the end of the program. Call `shutdown` and do not only drop: a `Telemetry` that is dropped sends nothing more.

## Installation shapes

| Shape | Here |
| --- | --- |
| One machine, boards, containers | as above |
| AWS Lambda | starts, but nothing sends at the end of an invocation: what is waiting goes at the next interval, when the environment runs again, or with `shutdown`. A page of metrics cannot be read there. Not tested |

A program that holds opened keys and is atoom's own does not take this crate.
