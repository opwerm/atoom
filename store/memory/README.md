# store/memory

The memory driver of the [item port](../docs/store-port.md): the item contract over a map under a mutex. For tests, and for a consumer that needs a store without a backend. It is there twice, in Go and in Rust, with the same behaviour: a host links the one of its own language. It keeps nothing across a restart. It passes the same [conformance suite](../conformance/docs/suite.md) as every other item driver.

| | |
| --- | --- |
| Go library | module `atoom.id/store/memory`: `New(Options)` makes a store; `Store.Handler()` is the Connect handler to mount in process or on a server; `Store.RunSweeper(ctx)` is the timer that a host runs beside it, `Sweep()` one tick of it; `Reset()` starts again with an empty store and a log with a new epoch. `Options` are the interval, the retention and `AllowRestore`, with the defaults below, and `Clock`, a clock for the tests of a host (the real clock when unset). [How to use it](docs/go.md) |
| Rust library | crate `atoom-store-memory`: `MemoryEngine::new()`; `.router()` is the ConnectRPC handler (register it on a server of your own); `.serve(socket, shutdown)` serves it on a UNIX socket (mode 0600, this process's uid; `.serve_with(config, shutdown)` takes a `ServerConfig` with its own group, mode and callers); `.sweep()` is one tick of the sweeper, which `serve` runs on a timer (`.with_sweep_interval(d)`, 30 seconds by default): it frees expired items and trims the change log past its retention (`.with_log_retention(d)`, an hour by default, at most 7 days); `.run_sweeper()` runs it for a consumer that serves `.router()` itself; `.reset()` starts again with an empty engine and a log with a new epoch; `.with_allow_restore(true)` turns on [`Restore`](../docs/store-port.md#restore), which is off by default |
| Thin main, in Rust | `store-memory --socket PATH`: serves on the socket (mode 0600, callers of this process's uid) until SIGINT or SIGTERM; `--sweep-interval DURATION` (30s by default) and `--changelog-retention DURATION` (1h by default, at most 168h), written as in Go and read as the rqlite driver reads them (`200ms`, `30s`, `1h30m`), 0 for the default; `--allow-restore` turns on `Restore`; `--version`. It serves [`Export`](../docs/store-port.md#export) as a snapshot, from a copy in memory |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE`: the [socket guard](../../docs/socket-guard.md) |

```rust
let engine = atoom_store_memory::MemoryEngine::new();
tokio::spawn(engine.clone().serve(&socket, std::future::pending()));
let cases = atoom_store_conformance::item_suite(atoom_socket::dial(&socket)).await;
```

The engine keeps items in a `BTreeMap` under a `Mutex`, a change log in a `Vec`, and an epoch minted when the log is made. Its tests run the suite over a socket, run it twice to prove that the suite removes what it wrote, and prove that a log made again by `reset` has another epoch and refuses a saved position.

Dependencies of the Go module: the port (with its packages `rules` and `export`), `common`, `socket` and `driver`. Dependencies of the crate: the port, [`atoom-store-conformance`](../conformance/README.md) (for the shared `rules`; the suite is a test), [`atoom-common`](../../common/README.md), [`atoom-socket`](../../socket/README.md), `tokio`, and with the feature `cli` (default: the thin main) `clap` and, for `src/main.rs` alone, [`atoom-otel`](../../otel/README.md). Where the code came from is in [provenance](../../docs/provenance.md#store).

## Telemetry of the thin mains

The thin mains in Go (`cmd/memory`) and in Rust (`store-memory`) send nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md). The libraries have no telemetry.

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |
