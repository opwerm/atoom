# search/postgres

The PostgreSQL driver of the [search port](../docs/search-port.md): the tables of one PostgreSQL schema, with a `tsvector` and a GIN index for the words. It uses no extension and no text search configuration of the server: the words are made before. It passes the [conformance suite](../conformance/docs/suite.md) on PostgreSQL 17, 18 and 19. It serves `Erase`.

| | |
| --- | --- |
| Go module | `atoom.id/search/postgres` (requires the port, the [engine](../engine/README.md) and pgx v5, pinned below 5.13.0; no other driver) |
| Library | `postgres.Open(ctx, Options{Settings, PGSchema, Schema, WordLists, Log})` connects and makes the tables if they are absent; `WriteHandler()` and `ReadHandler()` are the two Connect handlers; `Close()` |
| Thin main | `cmd/postgres`: `postgres serve --declaration FILE [--word-lists DIR] --socket PATH --read-socket PATH [connection] [--schema NAME]`, `postgres version`. Exit 3 for a schema of another build |
| Connection | `--dsn` (a libpq connection string; without it `PGHOST` and the other libpq variables), and explicit values that replace it: `--host`, `--port`, `--database`, `--user`, `--password-file`, `--tls-ca`, `--tls-cert`, `--tls-key`, `--tls-server-name`, `--max-conns` |
| Guard flags | as in [search/sqlite](../sqlite/README.md): `--allow-uid`, `--read-allow-uid`, `--allow-any-uid`, `--socket-gid`, `--socket-mode` |

- **The words beside a place** ([the rule](../docs/search-port.md#where-the-words-of-a-query-must-hold)) are part of the `tsvector` of its row. What they cost is in [the measurements](docs/measurements.md#with-and-without-the-words-beside-a-place).
- **One schema is one build of one search** (`--schema`, default `atoom_search`). The next build is another schema of the same database. To take an old one away: `drop schema ... cascade`.
- **The role** owns its schema, or may create one in the database. It needs no other right, also for `Erase`.
- **The database is encoded in UTF8**; another one is refused. Its locale does not matter: names are compared byte by byte.
- **Several drivers may serve one schema.** One write to a scope runs at a time; writes to different scopes run beside each other.
- **TLS:** with `--tls-ca` the driver verifies the server's certificate and name, never falls back to a connection in the clear, and reads the client certificate again at each new connection. pgx is pinned as in [store/postgres](../../store/postgres/README.md).
- **The server's own log can hold words.** With `log_statement`, `log_min_duration_statement` or `auto_explain` PostgreSQL writes the values of statements, and `log_parameter_max_length = 0` stops that. Set it where the log goes further than the database.
- **After a large load,** `vacuum` the table `part` and `reindex index concurrently part_words`, or call `Erase`. Until then queries can be slow and the index several times too large ([measurements](docs/measurements.md)).
- **The planner has no statistics of the contents.** The driver sets them to 0 for every column with data of a document, because PostgreSQL's statistics are samples of the values (below, `Erase`), and gives its queries an order that does not need them.

What `Erase` does is in [docs/erase.md](docs/erase.md), and measurements are in [docs/measurements.md](docs/measurements.md).

## Tests

`just conformance` runs the kit against the thin main on a PostgreSQL in a container, and then the tests of this module against the same server ([conformance.sh](conformance.sh)). `ATOOM_POSTGRES_DSN` names another throwaway server; `TestEraseLeavesNothing` reads its files and needs a superuser. Without a server these tests are skipped and say so, and `ATOOM_REQUIRE_POSTGRES=1` makes that a failure. The TLS tests need no server.
