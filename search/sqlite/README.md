# search/sqlite

The SQLite driver of the [search port](../docs/search-port.md): one file, with FTS5 for the words, in pure Go. It passes the [conformance suite](../conformance/docs/suite.md). It serves `Erase`. It has no index of vectors: `Capabilities.vectors` is false, and it does not serve the [vector services](../docs/search-port.md#vectors).

| | |
| --- | --- |
| Go module | `atoom.id/search/sqlite` (requires the port, the [engine](../engine/README.md) and `modernc.org/sqlite`, which has FTS5 and needs no C compiler) |
| Library | `sqlite.Open(ctx, Options{Path, Schema, WordLists, Readers, Log})` opens or makes the file; `WriteHandler()` and `ReadHandler()` are the two Connect handlers; `Close()` |
| Thin main | `cmd/sqlite`: `sqlite serve --db PATH --declaration FILE [--word-lists DIR] --socket PATH --read-socket PATH [--readers N]`, `sqlite version`. Exit 3 for a file of another build |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE` (the group and the mode are for both sockets), and `--read-allow-uid UID` for the callers of the read socket (the callers of `--allow-uid` when it is not given): the [socket guard](../../docs/socket-guard.md) |

```go
schema, err := search.ParseDeclaration(declaration)
d, err := sqlite.Open(ctx, sqlite.Options{Path: "/var/lib/app/search.db", Schema: schema, WordLists: "/usr/share/app/wordlists"})
mux.Handle(d.WriteHandler())
```

- **The best match** ([the order](../docs/search-port.md#the-order)) is served; what it costs is in [the measurements](docs/measurements.md#the-best-match).
- **The words beside a place** ([the rule](../docs/search-port.md#where-the-words-of-a-query-must-hold)) are a column of the word index. They cost little for short mails and much for large ones; what they cost a query is in [the measurements](docs/measurements.md#with-and-without-the-words-beside-a-place).
- **The file** is made with the mode 0600. SQLite keeps `-wal` and `-shm` files beside it. Every word, id and value is in it in clear.
- **One write at a time**, and `Readers` queries beside it. A query sees the state before a write or after it. The connections that read cannot write.
- **A write that was answered is on the disk** (`synchronous = full`).
- **The disk of the temporary files:** lists of a query stay in memory. `Erase` writes a copy of the living data, every word, id and value in clear, to a temporary file in the first of `SQLITE_TMPDIR`, `TMPDIR`, `/var/tmp`, `/usr/tmp` and `/tmp` that can be written. Give `SQLITE_TMPDIR` a directory on a disk that is protected like the one of the file ([docs/erase.md](docs/erase.md)).

What `Erase` does is in [docs/erase.md](docs/erase.md), and measurements are in [docs/measurements.md](docs/measurements.md).

## Telemetry

The thin main sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |
