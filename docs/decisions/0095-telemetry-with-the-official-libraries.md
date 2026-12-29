# 0095. Telemetry with the official OpenTelemetry libraries, in mains and hosts alone

Status: accepted, 2026-12-29 (the owner's decision). Built: the hook ([`atoom.id/common/observe`](../../common/README.md), in Rust [`atoom_socket::observe`](../../socket/README.md)), the library [`otel`](../../otel/README.md) in Go and Rust, and the thin mains of the drivers, in Go and in Rust; not released. It changes part of [0053](0053-a-block-moves-in-at-its-second-consumer-its-origin-adopts-it-and-an-unused-piece-leaves-the-release-table.md).

## Context

A program of atoom writes a log to stderr and nothing else. An operator who runs one wants to see its calls: how many, how long, how many fail. The libraries of atoom are linked into hosts that have telemetry of their own, or want none. Some programs of atoom hold opened keys, and what they say about their work can say something about the keys.

## Decision

1. **A library reports to a hook and has no telemetry.** `common/observe`, of the standard library alone, is what a port tells of its calls. No library package of atoom imports an OpenTelemetry or Prometheus library; `just check-telemetry` holds that.
2. **The official libraries, in mains and hosts.** `atoom.id/otel` connects the OpenTelemetry SDK, its OTLP/HTTP exporters and its Prometheus reader: `Run` for a thin main, `Start` for a host. A program that is not over a driver of the port `key` may require it, and a driver module with a main of its own outside that port, for that main.
3. **Nothing leaves without an address.** Without the standard variables of an address no exporter is made and no connection opened. `--metrics` gives the metrics to be read, on a listener of its own that is off without the flag. `http` without TLS goes to loopback alone unless a flag, not a variable, says otherwise.
4. **Traces are off** unless `OTEL_TRACES_EXPORTER=otlp` and there is an address. Only `traceparent` is sent and taken, and taken only from a caller the program trusts; never `tracestate` or `baggage`.
5. **A field is sent only when it is on the list** ([`testdata/fields.txt`](../../otel/testdata/fields.txt)) and has the shape the list gives it. An error is sent as its code word, never as its text. No text, vector, key, name of a file or address of a peer is on the list. The message of a log line is sent as it is, so it is a constant (`sloglint`, `static-msg`).
6. **The ports that use keys have no sum and no span.** Their durations are counters in buckets: a sum of a histogram gives the exact time of one signature. No exemplar, no smallest and no largest value is sent. The PIN release is counted by its outcome alone.
7. **A program of atoom that uses keys never sends:** the mains of the drivers of the port `key` and the programs over one of them (`atoom-aws`, `atoom-unseal`) do not take `atoom.id/otel`, and `just check-isolation` holds that. A host that embeds such a driver decides for itself, and what the hook tells it is limited as in 6.

`otel` moves into atoom before a second product holds a copy of it. [0053](0053-a-block-moves-in-at-its-second-consumer-its-origin-adopts-it-and-an-unused-piece-leaves-the-release-table.md), section 2, asks a helper to wait for the second copy; this one is used by the thin mains of atoom itself, which is where the second and every later use are. Its consumers, for section 3 of that record, are those mains.

## Consequences

- A thin main gets telemetry with two flags and one call around its serving.
- A driver module with a main requires the OpenTelemetry modules, so they are in the module graph of a consumer of the library, though none of their packages is linked.
- Such a program is larger and uses more memory: `embed/openai` went from 10.0 to 14.4 MiB, and at rest from 10.0 to 14.6 MiB of memory without an address ([measured](../../embed/openai/README.md#telemetry)). `blob/fs` in Rust went from 4.6 to 10.1 MiB, and at rest from 3.0 to 5.3 MiB ([measured](../../blob/fs/README.md#telemetry)). Most of that is pages of the executable: of its own, `embed/openai` holds some 1 MiB more without an address and some 4 MiB more with one, on both architectures ([measured](../../otel/README.md#what-it-costs-a-program)).
- The exporter of traces links gRPC, so a release is built with `-tags grpcnotrace`, which `just release-check-table` holds.
- On AWS Lambda a frozen environment sends nothing until it runs again.

## Roads not taken

| Road | Why not |
| --- | --- |
| Small exporters of our own (OTLP, Prometheus text) | The formats and their behaviour under faults are the libraries' work. Our own would be a second implementation to keep in step |
| The SDK in the libraries | Every consumer would link it, and a host could not choose its own |
| `connectrpc.com/otelconnect` | It instruments the handlers of Connect: calls made in the process would not be seen, and it chooses its own attributes, against the list of 5 and the rule of 6 |
| `go.opentelemetry.io/contrib/exporters/autoexport` | It chooses exporters and protocols from the environment, with more of them linked, gRPC exporters among them. Here one protocol is enough, and nothing may be switched on that this record does not name |
| Traces on by default, as the specification has it | A span for each call costs and shows more than a count, and an operator asks for it |
