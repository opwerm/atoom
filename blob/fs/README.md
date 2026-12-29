# blob/fs

The fs driver of the [blob port](../docs/blob-port.md): the blob contract over a local directory, with a write-once `Create` and a conditional `Put` of a pointer. It passes the [conformance suite](../conformance/docs/suite.md). **Linux only**: it opens every path with `openat2`.

| | |
| --- | --- |
| Library | crate `atoom-blob-fs`: `Fs::open(root)` opens the directory and `.with_pointers(names)` declares its pointers; `service::Service(fs).router()` is the ConnectRPC handler; `suite::run_temp()` is the backend suite (modes, the root checks, the race of 32 creators, the flock between two drivers, the removal of old temporary files, the depth of a path, the fallback of `openat2`) that a host may run from a command of its own. `Fs` itself is the shared library [`atoom-blob-fsdir`](../fsdir/README.md), re-exported |
| Thin main | `blob-fs serve --socket PATH --root DIR [--pointer NAME]...` (`--pointer` declares a pointer, the last segment of an object that `Put` may overwrite, repeatable; without it every object is written once; a socket of mode 0600 that admits this process's uid, until SIGINT or SIGTERM; removes the temporary files an earlier crash left, those written over an hour ago, and serves even when that fails); `blob-fs check --root DIR [--pointer NAME]...` (exit 3 when the root cannot be served); `blob-fs version` (and `--version`) |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE`: the [socket guard](../../docs/socket-guard.md) |
| Feature | `cli` (default): the flags, the socket and the telemetry of the thin main (`clap`, `atoom-socket`, `tracing-subscriber`, `atoom-otel`). A consumer that mounts `router()` in a host of its own turns the default features off |

How the directory works is in [../fsdir/docs/fsdir.md](../fsdir/docs/fsdir.md); what this driver adds is in [docs/fs.md](docs/fs.md). Where the code came from is in [provenance](../../docs/provenance.md#blob).

A host that wants more than the guard of the thin main (names for its callers, a call graph, its own command line) does not use the thin main: it opens the `Fs`, registers `Service(fs).router()` on its own server, and may call `suite::run_temp()` from a `conformance` command of its own. That is the seam: the driver knows nothing of who calls it.

The macOS jobs of CI leave this crate out (`[package.metadata.atoom] os = ["linux"]`; `tools/scripts/rust-skip.sh`), and say so in their log.

Dependencies: the port, [`atoom-blob-fsdir`](../fsdir/README.md), `tempfile` (the backend suite), `tokio`, and with the feature `cli` [`atoom-socket`](../../socket/README.md), `clap` and, for `src/main.rs` alone, [`atoom-otel`](../../otel/README.md). [`atoom-blob-conformance`](../conformance/README.md) is a test dependency.

## Telemetry

`serve` of the thin main writes its log to stderr. **Nothing leaves the machine unless an address is set** in the standard variables of OpenTelemetry, such as `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318`. With one, the log is also sent, at the level of `RUST_LOG` (from `info` without it, where stderr has errors alone), with the count and duration of the calls of the port; `OTEL_TRACES_EXPORTER=otlp` adds a span for each call. No path, no byte of an object and no etag is sent ([what is sent](../../otel/README.md)). The library itself has no telemetry and requires none.

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, on a listener of its own. It checks no caller: a TCP address other than loopback shows the metrics to the network, and an empty host means every interface. A UNIX socket has mode 0600 |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

Measured on 2026-12-29, Linux amd64, Rust 1.100.1, the release profile for musl, with `RUST_LOG=info`, against a stand-in of a collector on loopback that reads metrics every second; resident memory, median of three runs, 6 seconds after the start and after 200 calls of `Create` with 14 bytes:

| The program | At rest | After 200 calls |
| --- | --- | --- |
| before it had telemetry | 3.0 MiB | 3.9 MiB |
| no address | 5.3 MiB | 6.9 MiB |
| `--metrics` alone | 5.8 MiB | 7.4 MiB |
| an address: logs and metrics | 6.3 MiB | 7.8 MiB |
| an address, traces on | 7.1 MiB | 8.7 MiB |

The executable grew from 4.6 to 10.1 MiB.
