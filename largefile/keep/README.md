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

## Reading

`Reader` reads a file, or a range of it, from the stores that hold it, **nearest first**. What the file is (path, size, SHA-256, piece size and piece hashes, as `largefile.NewHasher` gave them) comes from the host's own record, never from a store.

```go
r := keep.Reader{
    Stores: []keep.Copy{{Name: "house", Client: houseClient}, {Name: "vault", Client: vaultClient}},
    Failed: func(f keep.Failure) { orderRepair(f) }, // which store, which file and place, and how; it must not block
}
body, err := r.Open(ctx, keep.File{Path: rec.Path, Sums: rec.Sums}, offset, length) // length 0: to the end
if err != nil {
    return err // no store gives the first bytes: *keep.ReadError names each
}
defer body.Close()
_, err = io.Copy(w, body) // an error here means that what was written is not the whole range
```

| Call | What it gives |
| --- | --- |
| `Open` | checked: whole pieces are asked for, each is checked against its hash, and only then given out. One piece is held in memory, whatever the range |
| `OpenAsIs` | the exact range as it comes, for a caller that proves the bytes itself. When a store fails in the middle, the next goes on at the same byte |

- **A whole read** (from 0 to the end) is also checked against the SHA-256 of the file. When that is wrong, the last bytes are not given out and the error is `largefile.ErrDigest`, never `io.EOF`.
- **Without piece hashes** a file is read whole, proven only at its end, or as it is. A checked part of it is `ErrNoPieces`.
- **Faults** are `wrong bytes` (another hash or size, too few, too many), `gone` (the store says it has no such file) and `unreachable` (no answer, an answer that broke off or stalled, any other refusal). No error and no failure holds a byte of the file or the text of a backend.
- **Which store is asked next:** each piece is asked of the nearest store first, so one wrong piece costs one piece of the next store. A store that did not answer, does not have the file or has another size is asked after the others for the rest of this read, so its idle time is not paid for every piece. As it is, a store whose stream failed goes to the back in the same way.
- **Time:** a store that neither answers nor sends a chunk for `Idle` (30 s) has failed. The time between two calls of `Read` is not counted. As it is, a stream stays open between the calls, and the driver ends one that is not taken for its `--download-idle` (2 min): the next `Read` then goes on with a new one and reports the failure. A checked read holds no stream open between the calls.
- A cancelled context ends the read with its error, and no store is blamed.
- A range that starts past the end is an error. One of no bytes asks no store.

It repairs nothing: the host decides what to do with a `Failure`.

## Not built

The later steps of the record: the state of each file with orders to delete, repair, the upload in pieces and the cache.
