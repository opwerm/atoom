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

`Store(client)` is a store of `blob/copies` behind a driver of the port, on a socket or in the process. A file is streamed, so one chunk of it is in memory. It has sizes in its listing and finds a name without reading it, so `FindGone` sees a copy that is gone or has another size. A break starts a file again, and one file is at most what the driver's `Create` takes: `copies` gives no piece hashes. `Upload` and the `Keeper`, which have them, [send in pieces](#uploads-in-pieces).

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

**A cache,** when a store is far ([design](../docs/cache-design.md)): `c, err := keep.NewCache(dir, 10<<30)`, then `keep.Reader{Stores: stores, Cache: c}`. It holds pieces as they are stored, in `dir/.pieces`, at most its size, the one used longest ago first to go, and checks each piece it serves. Only the checked read of a file with piece hashes uses it. It is for one process, and may be removed at any time.

## The keeper

A host that keeps its list of files and marks in a database (`Files`, as `atoom.id/largefile/postgres` has it) does not run `copies` by itself: a `Keeper` is the work on one store. It starts no timer; the host calls its methods in a loop.

```go
k, err := keep.NewKeeper(keep.KeeperOptions{
    Name: "vault", Client: vaultClient, Delete: vaultDeletes, // Delete may be nil
    From: []keep.Copy{{Name: "house", Client: houseClient}},  // nearest first
    Word: copies.Outside, ReadBack: 90 * 24 * time.Hour, Files: db,
    Alert: func(a keep.Alert) { ... },
})
for run.Err() == nil { // pausing the store ends run
    report(errors.Join(k.Copy(run), k.ReadBack(run), k.FindGone(run)))
    wait(run, interval)
}
```

| Call | What it does |
| --- | --- |
| `Copy` | 100 files with no good copy: copies them from another store, or reads what the store has under the name; a bad copy waits for `Replace` |
| `ReadBack` | 100 copies that are due are read again |
| `FindGone` | one page of the listing, and at most 10 calls of `Files.Between`: a page of few names over very many files takes several calls. At the end of the listing one alert with the number of unknown names, which `Unknown` lists. A name whose question fails is returned as an error and does not stop the listing |
| `Replace` | good bytes in the hand: deletes a copy that it read wrong twice, under a permit, and uploads |

- **`Upload(ctx, client, f, open, ...)`** sends a file and is nil only when the store holds exactly its bytes; other bytes are `ErrDiffers`, and nothing changes.
- **Keep the bytes until `Replace` returns nil.** Between the delete and the upload they may be the only good ones. `*WaitError` says that a delete got no answer: call again after that time.
- **A copy that no longer matches its name is never deleted** unless the right bytes are with the caller, and nothing is uploaded while a delete may still land.
- **Alerts are said again.** Each round of `Copy` that passes a bad copy, or a missing one that no other store gives, says `bad in a copy` again: a process may end between writing a finding and saying it.
- **No call waits for the file of another,** so a `Replace` does not wait for a long reading. `BytesPerSecond` is one limit over everything that a `Keeper` sends to its store and reads from it; a listing and the question for one name are not slowed.

## Uploads in pieces

A file of two pieces or more goes [in pieces](../docs/largefile-port.md#uploads-in-pieces), where the store takes them, when it is too large for one `Create`, or with a place for the token:

```go
err := keep.Upload(ctx, vault, f, open, keep.Resume(db, "vault")) // db keeps the token: postgres.DB is a keep.Tokens
```

- **After a break,** also of the process, the next call goes on: the file is read again from its start, and only the pieces the store does not hold are sent.
- **`postgres.DB` keeps the token in the reserved row,** so only between `Reserve` and `Record`. The `Keeper` keeps the tokens of its own uploads in memory: after a restart it sends the file again from its start.
- **Before its `Commit` the `Keeper` asks the mark again,** and answers `*WaitError` while a delete may still land. `Upload` asks nothing: its name was never deleted.
- At `Commit` a store may read the whole file, so from `Commit` on the call has time for that, at 10 MiB a second, beside the idle time. Before it the idle time holds.
- **After its own delete `Replace` begins a new upload,** and tries to abort the old one: S3 refuses to complete one that was begun before a delete of the name.
- **A store on S3 needs more rights** for this than for one `Create`: `s3:PutObject`, `s3:ListMultipartUploadParts` and `s3:AbortMultipartUpload`, and with a KMS key `kms:Decrypt` ([the driver](../s3/README.md#in-pieces)).
- **When the store refuses an upload in pieces by a rule,** as for a right that is missing, the `Keeper` says the alert `PiecesRefused` once, tries one `Abort`, and until a new `Keeper` is made sends every file that one `Create` takes by one `Create`: `Copy` from its next round on, `Replace` in the same call, since it has deleted the bad copy by then. A larger file has no other way and keeps the error, which is a failure of the copy and not a store that is only read. `Replace` cannot ask before its delete: the store answers `taken` to a `Begin` while the name holds a file, and some rights are only asked for when the bytes come. `Upload` does not fall back. After `PiecesRefused` a `Keeper` stays with one `Create` until the program restarts, so on a poor line a file starts from zero after each break and has to arrive within `UploadMax`.
- **A part that was cut off,** by the idle time or by the caller, can still reach S3 after a later `Abort` of its upload, as can a part that another call on the same file is sending at that moment: it then stays, with the upload, until the lifecycle rule removes it. Within one call no `Abort` is sent while its own part is under way.

## Not built

The later steps of the record: deleting for good with its orders, and repair from another store without the bytes in hand.
