# search/engine

What the SQL drivers of the [search port](../docs/search-port.md) share: the two services of `atoom.search.v1alpha1` over any database that runs a list of statements in one transaction. A driver gives it the database and a dialect and has no rule of its own about words, tenants, filters or pages, so every driver gives the same answers.

| | |
| --- | --- |
| Go module | `atoom.id/search/engine` (requires the port, the common types, the words library, and for the package `host` the module `socket`; no database client) |
| Library | `engine.OpenWords(schema, lists)` opens the words library as the declaration says; `engine.Open(ctx, Options{Database, Dialect, Words, ...})` makes the tables or refuses those of another build, and returns a `Service`: `WriteHandler()` and `ReadHandler()` are the two Connect handlers to mount |
| Dialects | `engine.SQLite()` (FTS5) and `engine.Postgres()` (tsvector) |
| Package `host` | what the thin mains share: the flags of the declaration, of its word lists and of the two guarded sockets, and the serving of both |
| Drivers | [search/sqlite](../sqlite/README.md), [search/postgres](../postgres/README.md) |

It is a library for drivers, not a driver: a host links a driver. The tables, the queries and the reasons are in [docs/engine.md](docs/engine.md).

## A database of your own

`engine.Database` has four methods: `Write` runs statements in one transaction and stops at one that must change a row and changed none, `Read` runs one query, `Erase` takes removed data out of the storage, and `Code` names an error for the log. No statement needs the answer of an earlier one, so a write is one request, also for a database that is reached over HTTP: this is how an rqlite driver uses the SQLite dialect as it is ([record 0063](../../docs/decisions/0063-search-is-a-port-of-its-own-beside-index.md)). Hold it to the [kit](../conformance/README.md).
