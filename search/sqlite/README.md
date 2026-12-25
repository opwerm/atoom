# search/sqlite

The SQLite driver of the [search port](../docs/search-port.md): one file, with FTS5 for the words, in pure Go. It passes the [conformance suite](../conformance/docs/suite.md). It serves `Erase`.

| | |
| --- | --- |
| Go module | `atoom.id/search/sqlite` (requires the port, the [engine](../engine/README.md) and `modernc.org/sqlite`, which has FTS5 and needs no C compiler) |
| Library | `sqlite.Open(ctx, Options{Path, Schema, Words, Readers, Log})` opens or makes the file; `WriteHandler()` and `ReadHandler()` are the two Connect handlers; `Close()` |
| Thin main | `cmd/sqlite`: `sqlite serve --db PATH --declaration FILE --socket PATH --read-socket PATH [--readers N]`, `sqlite version`. Exit 3 for a file of another build |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE` (the group and the mode are for both sockets), and `--read-allow-uid UID` for the callers of the read socket (the callers of `--allow-uid` when it is not given): the [socket guard](../../docs/socket-guard.md) |

```go
schema, err := search.ParseDeclaration(declaration)
w, err := words.New(words.Options{Languages: schema.Languages()})
d, err := sqlite.Open(ctx, sqlite.Options{Path: "/var/lib/app/search.db", Schema: schema, Words: w})
mux.Handle(d.WriteHandler())
```

- **The file** is made with the mode 0600. SQLite keeps `-wal` and `-shm` files beside it. Every word, id and value is in it in clear.
- **One write at a time**, and `Readers` queries beside it. A query sees the state before a write or after it. The connections that read cannot write.
- **A write that was answered is on the disk** (`synchronous = full`).
- **The disk of the temporary files:** lists of a query stay in memory. `Erase` writes a copy of the living data to a temporary file without a name, in the directory of `SQLITE_TMPDIR`, or `/var/tmp`.

What `Erase` does is in [docs/erase.md](docs/erase.md), and measurements are in [docs/measurements.md](docs/measurements.md).
