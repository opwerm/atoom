# largefile/keep

What a host that keeps large files needs beside the [large file port](../docs/largefile-port.md) ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). Like [`blob/copies`](../../blob/copies/README.md) it opens no address and starts no timer. Go: module `atoom.id/largefile/keep`.

```go
c, err := copies.New(copies.Options{
    Source: copies.Dir("/var/lib/example/files"),
    State:  state,
    Targets: []copies.Target{
        {Name: "house", Word: copies.Home, Store: keep.Store(houseClient)},
        {Name: "vault", Word: copies.Outside, Store: keep.Limit(keep.Store(vaultClient), 2<<20)}, // 2 MiB a second
    },
})
```

## The store

`Store(client)` is a store of `blob/copies` behind a driver of the port, on a socket or in the process. A file is streamed, so one chunk of it is in memory. It has sizes in its listing and finds a name without reading it, so `FindGone` sees a copy that is gone or has another size. A break starts a file again, and one file is at most what the driver's `Create` takes.

**Give each file a line of its own,** so that one bad file holds up nothing, and give `copies` only the files that are not finished.

## The largest speed

`Limit(store, bytesPerSecond)` slows the reader of `Create` and of `Open`, so copying and reading back share one limit. It keeps no state. The waits are part of the upload: the driver's largest time for one (6 h by default) must allow for the largest file at this speed, and 64 KiB must take less than its idle time (30 s).

## Pausing a store

The host's loop: it ends a running pass through its context, and then calls no `CopyStore`, `ReadBack` or `FindGone` for that store, so it calls `CopyStore` for each store and not `Copy`. Nothing new is kept. **The store stays a target,** so the report still counts it: the words it gave stand, and their "found" dates grow old. A file that only a paused store would bring outside keeps ageing; that is true, and the host's alert on it may say "paused".

## Not built

The later steps of the record: reading with another store in the middle, the state of each file with orders to delete, the upload in pieces and the cache.
