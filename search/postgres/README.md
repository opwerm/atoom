# search/postgres

The PostgreSQL driver of the [search port](../docs/search-port.md): the tables of one PostgreSQL schema, with a `tsvector` and a GIN index for the words. The word search uses no extension and no text search configuration of the server: the words are made before. The [vectors](#vectors) need the extension [pgvector](https://github.com/pgvector/pgvector), which is optional. It passes the [conformance suite](../conformance/docs/suite.md) on PostgreSQL 17, 18 and 19. It serves `Erase`.

| | |
| --- | --- |
| Go module | `atoom.id/search/postgres` (requires the port, the [engine](../engine/README.md) and pgx v5; no other driver) |
| Library | `postgres.Open(ctx, Options{Settings, PGSchema, Schema, WordLists, ApproximateVectors, Log})` connects and makes the tables if they are absent; `WriteHandler()` and `ReadHandler()` are the two Connect handlers of the search, `VectorWriteHandler()` and `VectorReadHandler()` those of the vectors; `Close()` |
| Thin main | `cmd/postgres`: `postgres serve --declaration FILE [--word-lists DIR] --socket PATH --read-socket PATH [connection] [--schema NAME] [--approximate-vectors]`, `postgres version`. Exit 3 for a schema of another build |
| Connection | `--dsn` (a libpq connection string; without it `PGHOST` and the other libpq variables), and explicit values that replace it: `--host`, `--port`, `--database`, `--user`, `--password-file`, `--tls-ca`, `--tls-cert`, `--tls-key`, `--tls-server-name`, `--max-conns` |
| Guard flags | as in [search/sqlite](../sqlite/README.md): `--allow-uid`, `--read-allow-uid`, `--allow-any-uid`, `--socket-gid`, `--socket-mode` |

- **The words beside a place** ([the rule](../docs/search-port.md#where-the-words-of-a-query-must-hold)) are part of the `tsvector` of its row. What they cost is in [the measurements](docs/measurements.md#with-and-without-the-words-beside-a-place).
- **One schema is one build of one search** (`--schema`, default `atoom_search`). The next build is another schema of the same database. To take an old one away: `drop schema ... cascade`.
- **The role** owns its schema, or may create one in the database. It needs no other right, also for `Erase`.
- **The database is encoded in UTF8**; another one is refused. Its locale does not matter: names are compared byte by byte.
- **Several drivers may serve one schema.** One write to a scope runs at a time; writes to different scopes run beside each other.
- **TLS:** with `--tls-ca` the driver verifies the server's certificate and name, never falls back to a connection in the clear, and reads the client certificate again at each new connection. A host that replaces `TLSConfig` on a configuration of pgx: see [store/postgres](../../store/postgres/README.md), which builds it the same way. `--tls-server-name` (`Settings.TLSServerName`) works only together with `--tls-ca`.
- **A host from the settings** (`--host`, `Settings.Host`): `sslmode` and the name that `verify-full` checks belong to that host, and a connection that the server or its certificate does not allow is refused. With `prefer`, the default, the driver uses TLS only; a server without TLS needs `sslmode=disable`. A password file (passfile) is searched with the host, port, database and user of the settings. To check the server, use `verify-full`, or the TLS files of the settings (`--tls-ca`).
- **The server's own log can hold words.** With `log_statement`, `log_min_duration_statement` or `auto_explain` PostgreSQL writes the values of statements, and `log_parameter_max_length = 0` stops that. Set it where the log goes further than the database.
- **After a large load,** `vacuum` the table `part` and `reindex index concurrently part_words`, or call `Erase`. Until then queries can be slow and the index several times too large ([measurements](docs/measurements.md)).
- **The planner has no statistics of the contents.** The driver sets them to 0 for every column with data of a document, because PostgreSQL's statistics are samples of the values (below, `Erase`), and gives its queries an order that does not need them.

## Vectors

The [vector services](../docs/search-port.md#vectors) are served on the same two sockets.

- **The extension is the host's to install:** `create extension vector` in the database, by a role that may. The driver looks for it at its start. Without it the word search works as before, `Capabilities.vectors` is false and every vector call is `unimplemented`, reason `rule`. Its own schema can be any one that the driver's role may use.
- **Two tables,** `vec_space` and `vec`, made beside those of the words and not part of the build: data that is there gets them at the next start. A vector goes with its document (`on delete cascade`). To move the extension away, drop these two tables first.
- **Exact by default:** every vector of every admitted document is compared, document by document.
- **`--approximate-vectors`** (`Options.ApproximateVectors`, pgvector 0.8 or newer) makes an [HNSW](https://github.com/pgvector/pgvector#hnsw) index for each space of at most 2,000 numbers, and asks it when a query admits more than 5,000 documents. A host that switches it on over many vectors waits for the index at the start, and writes of vectors wait meanwhile. Its limits:
  - it can miss some of the nearest, more so for vectors that do not cluster ([measurements](docs/measurements.md#vectors));
  - the graph is built over all vectors, so which ones it misses, and how long it takes, can depend on documents that the reader may not see. It never returns one, and never fewer than asked for them: when it gives fewer, the driver compares exactly;
  - a filter that admits few of very many is slower through the index than exactly;
  - removed vectors stay in the graph until PostgreSQL's vacuum.

What `Erase` does is in [docs/erase.md](docs/erase.md), and measurements are in [docs/measurements.md](docs/measurements.md).

## Telemetry

The thin main sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## Tests

`just conformance` runs the kit against the thin main on a PostgreSQL in a container, and then the tests of this module against the same server ([conformance.sh](conformance.sh)). `ATOOM_POSTGRES_DSN` names another throwaway server, and `ATOOM_PGVECTOR_DSN` one with pgvector for the tests of the vectors (`ATOOM_REQUIRE_PGVECTOR=1` makes its absence a failure); `TestEraseLeavesNothing` reads its files and needs a superuser. Without a server these tests are skipped and say so, and `ATOOM_REQUIRE_POSTGRES=1` makes that a failure. The TLS tests need no server.
