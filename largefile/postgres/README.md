# largefile/postgres

The state of large files in the host's PostgreSQL database ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md), section 7): which files there are, and what is known of each in each store. It is the [`keep.Files`](../keep/README.md) of a host that has PostgreSQL. A library only: no program. Go: module `atoom.id/largefile/postgres`. The reasons are in [the design](../docs/postgres-design.md).

## How a host uses it

At each start: `Migrate` (or `Check`, when the host migrates itself), `New`, and `AddStore` for each store.

```go
if err := postgres.Migrate(ctx, pool, "files"); err != nil {
    return err
}
db, err := postgres.New(postgres.Options{Pool: pool, Schema: "files"})
if err != nil {
    return err
}
if err := db.AddStore(ctx, "vault"); err != nil {
    return err
}
```

A file comes in, and its bytes lie in a synced file that `open` reads. The host reserves the name and commits, uploads, and records the file in the transaction that writes its message:

```go
var there *keep.RecordedError
switch err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return db.Reserve(ctx, tx, f) }); {
case errors.As(err, &there): // known: only a damaged copy needs these bytes
    for _, store := range there.Damaged {
        failed(store, keepers[store].Replace(ctx, f.Path, open)) // *keep.WaitError: keep the bytes, and call again
    }
case err == nil:
    failed("vault", keep.Upload(ctx, vault, f, open)) // when nil, in the message's transaction: db.Record(ctx, tx, "vault", f)
}
for run.Err() == nil { // the loop of one store; pausing it ends run
    report(errors.Join(k.Copy(run), k.ReadBack(run), k.FindGone(run)))
    wait(run, interval)
}
```

`failed`, `report` and `wait` are the host's. `keep.Keeper` and `keep.Upload` are [`keep`](../keep/README.md)'s.

## The calls that are not of `keep.Files`

| Call | What it does |
| --- | --- |
| `Reserve`, `Record`, `Adopt` | in the host's `pgx.Tx`, at READ COMMITTED. Call them last in it. After a deadlock (`40P01`) run the transaction again; after `ErrOther` from `Record` or `Adopt` roll it back |
| `Reserved`, `GiveUp` | the names that are reserved and not recorded, the oldest first, and freeing one. **A reserved name has no time limit**; only the host or a person gives one up |
| `AddStore` | makes a store known, and marks the older files in batches of 5,000. It goes on where a broken call came to |
| `Adopt` | records files that are in a store already, asking no store. It spreads their first reading back over the given time |
| `OldestMissingIn` | when the oldest file without a good copy in one of the stores was recorded |
| `Migrate`, `Check`, `Script` | the tables; `Script` is the same SQL for the host's own tool |

Files have names of 1 to 1,024 octets of UTF-8 without NUL, stores of 1 to 63.

## The database

- Its own schema, which the host names. Every statement names it, so `search_path` does not matter.
- PostgreSQL with `fsync` on, the primary, encoding UTF-8. Anything else is refused.
- Each write raises `synchronous_commit` to `on` for its transaction when it is `off` or `local`. That is the only setting of the host's transaction that the library changes. Whether a failover keeps a commit is the cluster's.
- The role needs USAGE on the schema, SELECT on `versions`, and SELECT, INSERT, UPDATE and DELETE on `gate`, `stores`, `files` and `marks` (locking the row of `gate` needs UPDATE). A role that migrates needs more; see `Script`.
- **Migrations** go forward and keep the data. A released file of `migrations/` never changes, and each version leaves a `testdata/v<n>.sql`.

## What it costs

One row for each file in `files` and one for each file and store in `marks`. The design reckons about 0.3 GB with the indexes for 500,000 files in one store with names of 40 octets, from the widths of the columns; **not measured**. Every write of the library's own is a short transaction of its own, committed to disk.

## What it does not do

- It calls no store: [`keep`](../keep/README.md) does.
- **Nothing is deleted for good.** `Permit` and `Answered` are only for replacing a bad copy.
- It never gives up a reserved name by itself.
- `AddStore` waits for the transactions that are recording, and those that start wait for it only for its first, short transaction. A host that records without pause can make that first transaction wait long.

## Tests

They need a PostgreSQL: `ATOOM_POSTGRES_DSN`, else they skip (`ATOOM_REQUIRE_POSTGRES=1` makes that a failure). `tools/scripts/conformance-store.sh` runs them, with the crash test, which kills and starts the container that `ATOOM_POSTGRES_CONTAINER` names.
