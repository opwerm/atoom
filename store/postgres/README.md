# store/postgres

The PostgreSQL driver of atoom: the [store port](../README.md) over five tables of one PostgreSQL schema. Versioned items with an expiry and declared indexes, conditions and all-or-none writes in one transaction, the counter of `Add` in one conditional write (and its idempotency key, [record 0044](../../docs/decisions/0044-an-idempotency-key-on-add-and-count.md)), the change log with its epoch, linearizable reads on the primary, and a sweeper for the space of expired items. It passes the [conformance suite](../conformance/docs/suite.md) against a real PostgreSQL with `--durability strict`. The design is [record 0029](../../docs/decisions/0029-the-postgres-store-driver.md) (accepted); how it works is [docs/design.md](docs/design.md).

| | |
| --- | --- |
| Go module | `atoom.id/store/postgres` (requires the port, the common types, `socket` and pgx v5; no other driver) |
| Library | package `postgres`: `Open(ctx, Settings)` makes a pgx pool; `New(Options)` takes the pool and a schema name and returns a `Service`; `Service.Handler()` is the Connect handler to mount in process or on a server; `Run(ctx, opts, sweep, host)` makes the tables, sweeps and serves on a server the host provides; `EnsureSchema`, `EnsureSchemaWithin`, `CheckSchema`, `SchemaSQL` and `SchemaScript` make, check and print the tables; `Service.SweepOnce` and `RunSweeper` free expired items and trim the log |
| Thin main | `cmd/postgres`: `postgres serve --socket PATH [connection] [--schema NAME] [--sweep-interval 30s] [--changelog-retention 1h] [--allow-restore]` (`--allow-restore`, or `Options.AllowRestore` in the library, turns on [`Restore`](../docs/store-port.md#restore), which is off by default), `postgres create-schema`, `postgres check` (exit 3 when the server or the tables are not right), `postgres schema` (prints the SQL), `postgres version` |
| Connection | `--dsn` (a libpq connection string; without it `PGHOST` and the other libpq variables), and explicit values that replace it: `--host`, `--port`, `--database`, `--user`, `--password-file`, `--tls-ca`, `--tls-cert`, `--tls-key`, `--tls-server-name` |
| Export | [`Export`](../docs/store-port.md#export) is a snapshot, read in one transaction on a connection of its own, one at a time for each process, for at most `--export-max-duration` (`Options.MaxExportDuration`; an hour). A long one holds vacuum back ([design](docs/design.md#export)) |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE`: the [socket guard](../../docs/socket-guard.md) |
| Where it came from | [provenance](../../docs/provenance.md#store-postgres) |

`serve` waits up to a minute for the server, makes the tables if they are absent, serves the contract on the socket (mode 0600, callers of this process's uid) and sweeps until SIGINT or SIGTERM. Several drivers may serve one store at once (a sidecar in each pod): the tables are made under a lock, a `Transact` locks the keys it names, and one sweeper runs at a time.

## Connecting

With CloudNativePG, the cluster's `-rw` service reaches the primary, and a client certificate that the cluster's CA signed authenticates the role:

```sh
store-postgres serve --socket /run/store/item.sock \
  --host store-rw.example.svc --database store --user store --schema store_durable \
  --tls-ca /etc/store/ca.crt --tls-cert /etc/store/tls.crt --tls-key /etc/store/tls.key
```

With `--tls-ca` the driver builds its own TLS configuration: it verifies the server's certificate and name (`verify-full`), never falls back to a connection in the clear, and reads the client certificate and key again at each new connection, so that a rotated certificate is used without a restart. A connection string's `sslmode=verify-full sslrootcert=… sslcert=… sslkey=…` works too.

With a host from the settings (`--host`, `Settings.Host`):

- `sslmode` and the name that `verify-full` checks belong to that host; a connection that the server or its certificate does not allow is refused.
- With `prefer`, the default, the driver uses TLS only; a server without TLS needs `sslmode=disable`.
- A password file (passfile) is searched with the host, port, database and user of the settings.
- To check the server, use `verify-full`, or the TLS files of the settings (`--tls-ca`).

`--tls-server-name` (`Settings.TLSServerName`) works only together with `--tls-ca`.

pgx keeps a client certificate that a connection string names by file (`sslcert`, `sslkey`) outside `TLSConfig`, and reads it again at each connection. A host that replaces `TLSConfig` on the configuration of `Settings.PoolConfig` drops that certificate without an error: copy the configuration with `pgconn.Config.Copy`, or name the files as `TLSCA`, `TLSCert` and `TLSKey`, which the driver puts into the configuration it builds. With `TLSCA` set, the `sslcert` and `sslkey` of the connection string are not used. `tls_test.go` holds the certificate to the handshake in each case (explicit files, the connection string, both, and a rotation).

A Go host links the library and mounts the handler in process:

```go
pool, err := postgres.Open(ctx, postgres.Settings{DSN: dsn, TLSCA: ca, TLSCert: cert, TLSKey: key})
if err != nil { ... }
if err := postgres.EnsureSchema(ctx, pool, "store_durable"); err != nil { ... }
svc, err := postgres.New(postgres.Options{Pool: pool, Schema: "store_durable"})
go svc.RunSweeper(ctx, postgres.SweepOptions{})
mux := http.NewServeMux()
mux.Handle(svc.Handler())
```

## What it keeps, and what the host keeps

- **Durability is `strict`** ([record 0012](../../docs/decisions/0012-store-durability.md)): every session commits with `synchronous_commit = on`, and a server with `fsync` off is refused at start. That a failover keeps an acknowledged write is the cluster's: a CloudNativePG cluster with a synchronous standby (`minSyncReplicas` of 1 or more). A host that needs `strict` across a failover deploys one; the driver cannot tell how a cluster is deployed.
- **Reads go to the primary.** A linearizable read is refused (`unavailable`) on a standby. A primary that is cut off from its cluster answers until the operator fences it.
- **Two stores of one host** (sluis's durable and temp ports) are two schemas (`--schema`) or two databases. The driver's role owns its schema; a role that may not create tables starts on tables that another role made from `store-postgres schema`, with `SELECT`, `INSERT`, `UPDATE` and `DELETE` on them.
- **The driver migrates no data.** Tables of another schema version are refused at start with the instruction to recreate the store's data.
- **What PostgreSQL said stays in the journal.** A refusal carries a code and the word `engine`, never the server's text.

## Telemetry

`postgres serve` sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## Tests

`just conformance` runs the store kit (`store-conformance --durability strict`) against this driver's thin main on two schemas, through its socket, with PostgreSQL in a container (the multi-arch image, pinned by digest, removed at the end); then the Go tests of this module against the same server, and last the crash test, which kills the container with SIGKILL, starts it again and finds every acknowledged write at its version. On a machine with no container runtime (the macOS CI runners) these are skipped and say so, and `go test` runs the tests that need no server: the rules, the TLS handshake against a listener of its own, and the refusals behind `strict` (a server with `fsync` off and a standby at start, a linearizable read on a standby) against a listener that speaks enough of PostgreSQL's wire protocol to answer with the settings a test picks (`durability_test.go`). `ATOOM_REQUIRE_POSTGRES=1` makes a missing runtime a failure; CI sets it on Linux.

## Binding by name

`postgres.Entry()` is the driver's entry for the registry of [`driver`](../../driver/README.md) ([record 0037](../../docs/decisions/0037-driver-selection-and-registration.md)): the name `store-postgres`, in process. It does what `serve` does without the socket: it makes the pool, makes the tables if they are absent, runs the sweeper and mounts the handler on an in-memory transport; the closing function stops them and closes the pool. Its settings (`postgres.EntrySettings`, strict: an unknown key is refused naming it): `dsn`, `host`, `port`, `database`, `user`, `passwordFile`, `tlsCa`, `tlsCert`, `tlsKey`, `tlsServerName`, `maxConns` (the fields of `Settings`), `schema`, `sweepInterval` and `retention` (durations as text, `"30s"`), and `allowRestore` (false by default: `Restore` is off). It declares `strict`, `tail_log`, `counter` and `counter_idempotent`, so a host may require all three of it. A host that reaches the driver's thin main over a socket binds it with `driver.Socket` instead and needs no entry.
