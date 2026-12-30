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
case errors.As(err, &there): // the file is known: only a damaged copy needs these bytes
    for _, store := range there.Damaged {
        failed(store, keepers[store].Replace(ctx, f.Path, open)) // *keep.WaitError: keep the bytes, and call again
    }
    report(saveMessage(ctx)) // the message is new all the same: it goes into the host's own table
case err != nil:
    return err // keep.ErrOther, a deadlock, a lost connection: nothing is reserved, so upload nothing, and try again later
default:
    failed("vault", keep.Upload(ctx, vault, f, open)) // when nil, in the message's transaction: db.Record(ctx, tx, "vault", f)
}
for run.Err() == nil { // the loop of one store; pausing it ends run
    report(errors.Join(k.Copy(run), k.ReadBack(run), k.FindGone(run)))
    wait(run, interval)
}
```

`saveMessage`, `failed`, `report` and `wait` are the host's. `keep.Keeper` and `keep.Upload` are [`keep`](../keep/README.md)'s.

## The calls that are not of `keep.Files`

| Call | What it does |
| --- | --- |
| `Reserve`, `Record`, `Adopt` | in the host's `pgx.Tx`, at READ COMMITTED. Call them last in it. After a deadlock (`40P01`) run the transaction again. After `ErrOther` from `Record` or `Adopt` roll it back: the error is a `*keep.OtherError` with the names |
| `Reserved`, `GiveUp` | the names that are reserved and not recorded, the oldest first, and freeing one. **A reserved name has no time limit**; only the host or a person gives one up |
| `AddStore` | makes a store known, and marks the older files in batches of 5,000. It goes on where a broken call came to |
| `Adopt` | records files that are in a store already, asking no store. It spreads their first reading back over the given time |
| `OldestMissingIn` | when the oldest file without a good copy in one of the stores was recorded |
| `Migrate`, `Check`, `Script` | the tables; `Script` is the same SQL for the host's own tool |

A file's name is a path of the port (segments joined by `/`, none empty or starting with a dot, at most 1,024 octets), so that every store can hold it. A store's name is 1 to 63 octets of UTF-8 without NUL.

## Uploads in pieces

`DB` is a [`keep.Tokens`](../keep/README.md#uploads-in-pieces): `keep.Upload(ctx, vault, f, open, keep.Resume(db, "vault"))` keeps the token of the upload in the reserved row, so that the next process goes on with it. Only a reserved name has a place for one, one at a time: for another name `SetToken` does nothing, and `Record` and `Adopt` clear it. A reserved name has no time limit, so neither has its token; what the store holds of an upload that nobody finishes is removed by the store's own rule.

## `Options.Late`

The longest time after which a delete that got no answer can still take effect; one hour when the host sets none, and never below `keep.MinLate` (10 minutes: the delete itself has one). While it runs, nothing is uploaded under that name. **Every process that works on one schema gives the same value.** A longer one is the safe side: it only makes a damaged copy wait longer for its new bytes.

## What a host watches

The alerts, and `OldestMissingIn` for the stores that must have everything: it says how long the oldest file has been without a good copy. An alert about a bad or missing copy comes again with each round of `Copy` that passes it, so one that was lost with a process is heard later.

## The database

- Its own schema, which the host names. Every statement names it, so `search_path` does not matter.
- PostgreSQL with `fsync` on, the primary, encoding UTF-8. Anything else is refused.
- Each write raises `synchronous_commit` to `on` for its transaction when it is `off` or `local`. That is the only setting of the host's transaction that the library changes. Whether a failover keeps a commit is the cluster's.
- The role needs USAGE on the schema, SELECT on `versions`, and SELECT, INSERT, UPDATE and DELETE on `gate`, `stores`, `files` and `marks` (locking the row of `gate` needs UPDATE). A role that migrates needs more; see `Script`.
- **Migrations** go forward and keep the data. A released file of `migrations/` never changes, and each version leaves a `testdata/v<n>.sql`.
- **Migration 2** (the token of an upload in pieces) changes the table `files`, so it waits for a transaction that is open on that table, at most 10 s, and all other work on the table waits meanwhile. When the 10 s pass it fails and changes nothing.
- **A program of the older version** that already runs goes on working after migration 2. One that starts again after it stays down: it does not know the schema (`ErrNewer`), and where `Check` is its health check, that fails too.
- **The way back** to version 1 is by hand, with the schema on the `search_path`, and it forgets the tokens:

  ```sql
  BEGIN;
  ALTER TABLE files DROP CONSTRAINT files_upload, DROP COLUMN upload_store, DROP COLUMN upload_token;
  DELETE FROM versions WHERE version = 2;
  COMMIT;
  ```

## What it costs

One row for each file in `files` and one for each file and store in `marks`. The design reckons about 0.3 GB with the indexes for 500,000 files in one store with names of 40 octets, from the widths of the columns; **not measured**. Every write of the library's own is a short transaction of its own, committed to disk.

## What it does not do

- It calls no store: [`keep`](../keep/README.md) does.
- **Nothing is deleted for good.** `Permit` and `Answered` are only for replacing a bad copy.
- It never gives up a reserved name by itself.
- `AddStore` waits for the transactions that are recording, and those that start wait for it only for its first, short transaction. A host that records without pause can make that first transaction wait long.

## Tests

They need a PostgreSQL: `ATOOM_POSTGRES_DSN`, else they skip (`ATOOM_REQUIRE_POSTGRES=1` makes that a failure). `tools/scripts/conformance-store.sh` runs them, with the crash test, which kills and starts the container that `ATOOM_POSTGRES_CONTAINER` names.
