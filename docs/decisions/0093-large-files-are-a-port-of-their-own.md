# 0093. Large files in several stores: a port of their own

Status: accepted, 2026-12-28 (the owner's decision). Step 1 is built, in 0.37.0 ([what it holds](#built-in-step-1)), and step 2 ([what it holds](#built-in-step-2)); of step 3, in 0.40.0, the delete service ([what it holds](#built-in-step-3-deleting)) and the state in PostgreSQL with the replacing of a bad copy ([what it holds](#built-in-step-3-the-state)); of steps 4 and 5, in 0.41.0, the upload in pieces ([what it holds](#built-in-step-4)) and the cache ([what it holds](#built-in-step-5)). **Changed 2026-12-29, the owner's decision:** a reserved name has no time limit ([section 7](#7-the-state-is-in-the-hosts-database)). It is the "files" half beside the "log" half of [0089](0089-a-log-of-files-that-never-change-is-copied-in-order.md).

## Context

Some programs keep large files that are written once, in one or several stores: an archive of messages, mail and files is the first, and others can follow. They must put a file as a stream, go on after a break, read a part, go on from another store when one fails, and prove the hash at the end. They must repair a damaged copy, and sometimes delete a file for good.

The [blob port](../../blob/docs/blob-port.md) cannot do this: a message holds a whole object, and there is no stream, no offset, no size and no delete ([0082](0082-encryption-that-a-host-does-not-notice.md), section 3).

## Decision

### 1. A new port beside `blob`

**The contract is `atoom.largefile.v1alpha1`, in the module `atoom.id/largefile`. The blob port does not change.**

| Why not more calls on `blob` | |
| --- | --- |
| its promise | whoever holds it cannot change history: it has no delete |
| its drivers | `fs`, `fsreadonly` and `s3` would each need every new call, or answer "unimplemented" |
| rules that refuse calls by name | the [receiver](../../blob/receiver/README.md) refuses `Put`, `Get` and `List` and admits the rest. A new call on the same service would pass that rule |
| its objects | a tile of a log and a file of some GB have other limits, deadlines and errors |

`just proto-breaking` allows new calls, and `blob` is not a contract that must never break ([0079](0079-the-key-and-seal-contracts-do-not-break.md)). So the reason is not the check. A new module breaks nothing.

Paths follow the rules of the blob port. There are two services:

| `LargeFileService` | |
| --- | --- |
| `Capabilities` | the largest file of one `Create`, the bounds of a piece, whether an upload can be resumed |
| `Create` | a stream of requests: first path, size and SHA-256, then chunks. Writes when the name is free, else `already_exists` / `taken` |
| `Begin`, `Part`, `Commit`, `Abort` | the same in pieces, for an upload that can go on after a break (section 4) |
| `Read` | path, offset and length (0: to the end); a stream of answers: the size first, then chunks |
| `Stat` | the size, the time, and the hash the store itself has checked, when it keeps one |
| `List` | names with size and time, one page at a time |

| `LargeFileDeleteService` | |
| --- | --- |
| `Delete` | one path. It succeeds only when the bytes are gone, or were not there |

**Deleting is a service of its own, mounted only when the host asks for it.** So it is off by default in every shape, and a rule that admits a caller to the first service admits nothing of the second. A file is never replaced, and there is no rename and no append.

### 2. The host says what a file is, before it is sent

A file is: its **name**, its **size** and the **SHA-256 of the bytes as they are stored**, and the **SHA-256 of each piece**. A piece has one size in a file: 8 MiB, or more for a file that would have over 10,000 pieces. The host computes all of them in one pass, with a writer that the library gives.

**The port and the library never see a key, and never the hash of the readable content.** So old objects in a host's own form stay possible: the library sees their bytes only, and without piece hashes proves them at the end. A sealed file ([0081](0081-sealed-files.md)) is sealed first; `Sum` gives its size and hash, and the piece hashes are of the sealed octets. A name is random and says nothing: never a hash of the content.

**The source can be read again from any place.** A stream that comes once is first written to a local file, which the host needs anyway to know the hash. A sealed file is sealed once: sealing again gives other octets, so an upload that is resumed reads the file that was spooled.

The pieces cost 32 octets for each 8 MiB, and buy three things: a part can be read and proven, a bad store is found at the piece where it is bad, and an upload that goes on is proven without reading the store.

### 3. Streams, over ConnectRPC

The contract is used in one process too ([0009](0009-connectrpc-in-process.md)): a Go host mounts a driver's handler over the in-memory transport, and no second Go interface is made. That is enough for the first user, and the same driver can run as a process of its own, which then alone holds the store's credentials and the delete service.

- **In:** a client stream as in [`convert`](../../convert/README.md): one header, then chunks of 1 MiB. `socket.Serve` bounds each message (4 MiB) and not the stream, so a file of any size passes and one chunk is in memory.
- **Out:** a server stream of chunks of 1 MiB. No bidirectional stream is needed, so HTTP/1.1 works too.
- **Time:** an upload is bounded by an idle time and a largest time that the driver is given, and a download by an idle time for each write. The largest time of today's `model.LimitUpload`, ten minutes, is too short here. No server of this port sets a default deadline on these calls.
- **A stream that breaks keeps nothing:** of a `Create` no file, of a `Part` no piece.
- **Nothing is compressed.**

The cost of the in-process road (framing and copies) is measured in the first step. 0009 allows a direct call only where a measurement shows that it is needed.

### 4. Going on after a break

```text
Begin(path, size, sha256, piece size, token or none) -> token, pieces the store holds
Part(token, number, size, sha256) <- chunks
Commit(token, the list of piece hashes) -> the name appears
```

- The token is opaque. It is kept in the file's reserved row (section 7). A token that is lost or unknown starts a new upload, so nothing depends on it.
- The store checks each piece against its hash.
- **The sender checks the whole.** It reads the source from the start also when it skips pieces, compares each with the host's list and the store's, and checks the SHA-256 of all of it before `Commit`. A source that changed is an `Abort`.
- `Commit` says what the store itself has checked: **the whole**, or **the pieces**. `fs` reads the file again and checks the whole. S3 cannot: for a multipart upload it offers a whole-object checksum only for CRC kinds, not SHA-256 ([AWS](https://docs.aws.amazon.com/AmazonS3/latest/userguide/checking-object-integrity-upload.html), read 2026-12-28). The date "found" of 0089 is still set only by reading back.
- An unfinished upload is never read or listed. It is removed after a time the host sets.

### 5. The drivers

**Two drivers, `largefile/fs` and `largefile/s3`, both in Go:** the library and its first users are Go, and the S3 client and the receiver's way of writing a file are Go already. A Rust driver comes when a Rust host needs one. Each is offered in every [installation shape](../installation-shapes.md) ([0085](0085-one-program-for-every-installation-shape.md)), with one exception: `fs` not on Lambda, which has no disk of its own that lasts.

| `fs` | |
| --- | --- |
| the root and the paths | checked as for the `blob` drivers; no name leaves the root |
| a file on its way | a temporary name that starts with a dot, in the target's directory. No path of a caller can be such a name |
| a piece | written at its place, the file synced, then noted in a small file beside it, synced too. So no file is stored twice |
| the end | the whole is read and checked, synced, then `link()`ed to the name, which fails when the name is taken, and the directory is synced |
| `Delete` | removes the name and syncs the directory |

| `s3` | |
| --- | --- |
| `Create` | one `PutObject` with `If-None-Match: *` and the SHA-256 of the whole, so S3 checks it; up to 5 GiB. The body is passed through, one attempt |
| in pieces | multipart upload: a piece is a part, each part with its SHA-256; `CompleteMultipartUpload` with `If-None-Match: *` ([AWS](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html)). A `409` there means the whole upload again |
| limits | 10,000 parts, each 5 MiB to 5 GiB but the last ([AWS](https://docs.aws.amazon.com/AmazonS3/latest/userguide/qfacts.html)) |
| left-overs | a lifecycle rule of the bucket ends incomplete uploads |
| `Delete` in a bucket with versions | a delete without a version only hides the object and succeeds, also under a lock ([AWS](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-lock-managing.html)). So the driver deletes each version, and needs the rights for that |
| a lock | `failed_precondition` / `locked`: ask again later. Only when proven, see below |

**A lock and a missing right look alike.** S3 answers the delete of a locked version with `403 Forbidden`, "Access Denied" ([AWS, how deletes work with Object Lock](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-lock.html#object-lock-how-deletes-work), read 2026-12-28), as it answers a caller without the right. So after a `403` the driver asks for the [retention](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObjectRetention.html) and the [legal hold](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObjectLegalHold.html) of that version, which are independent of each other. It says `locked` only when one of them proves it: a retention that has not ended, or a hold that is on. Otherwise, and when it may not ask (`s3:GetObjectRetention`, `s3:GetObjectLegalHold`), it answers `permission_denied` / `rule`, and its log names once the right that is missing. It never guesses, and never asks to pass a lock. **Not tried.**

`digest` (the bytes do not have the hash that was said) and `locked` are new reason words.

### 6. The library

`atoom.id/largefile/keep`. Like `copies` it opens no address and starts no timer.

**Copying stays [`blob/copies`](../../blob/copies/README.md).** Each file is a line of its own, so one bad file holds up nothing, and `home` and `outside` mean what they mean for a log. `keep` gives `copies` a store that streams over the new port. Small changes to `copies`, while it is not released: `Store.Create` gets the file and not only its size (S3 wants the hash before the bytes), its bound for one file becomes an idle time, `Store.List` pages and gives sizes, and the state can forget a line. The host gives `copies` only the files that are not finished.

**A largest speed** for a store is a wrapper around that store in `keep`: it slows the reader of `Create` and of `Open`, so copying and reading back share one limit. It keeps no state. A driver's largest time for an upload must allow for it.

**Pausing a store** is the host's loop: it ends a running pass, and then calls no `CopyStore`, `ReadBack`, listing or delete for that store. The setting is the host's, and nothing new is kept. **The store stays a target,** so the report still counts it: the words it gave stand, and their "found" dates grow old. A file that only a paused store would bring outside keeps ageing, and `OldestNotOutside` with it; that is true, and the host's alert on it may say "paused". A paused store raises no alerts of `copies`, because no pass runs. Its open orders wait.

**Finding what is gone, without reading.** `copies` today lists a store only when it has no marks for a line, and then reads what it finds; otherwise a lost copy is noticed by `ReadBack`, which reads. A new pass in `copies` uses the same `Store.List`: one page of names at a time. The host gives the files between the last position and the end of the page. One that was put before the listing began, is not in it, and is not found when asked for by name, loses its word as `ReadBack` would do it (`bad in a copy`, gone), and the next `Copy` adds it. A wrong size is a damaged copy. The pass returns where it came to; the host keeps that one string, and a lost one starts from the beginning. A name in the page that the host does not know is an alert, and stays.

**Reading.** From the nearest store, and when it fails, from the next one at the same place. Two ways for a part:

| Way | What it does |
| --- | --- |
| checked (the default) | asks for whole pieces, checks each against its hash, and only then gives out its bytes. A wrong piece is read from another store |
| as it is | gives the exact range. For a caller that proves the bytes itself |

A whole read also checks the SHA-256 of the file and gives an error in place of the end when it is wrong. A sealed file is read as it is: `age` proves each of its 64 KiB chunks, the library's `Span` says which octets to ask for ([0081](0081-sealed-files.md), section 5), and a chunk that does not open makes the host ask the next store. The chunks and the pieces need not line up. A file recorded without piece hashes is proven only at its end.

**A cache,** when a store is far: a directory of one process with a largest size, holding pieces as they are stored, the one used longest ago first to go. A piece is checked each time it is served. So a large file takes no more room than what is read of it, and nothing readable lies there for a sealed file.

**Repair.** A copy that is found bad loses its word. When the store has the delete service: a good copy is read to its end just then, the bad one is deleted, and the next pass of `copies` adds it again. Without the service, or under a lock, it stays, with an alert. **Never because two stores differ.**

**Deleting.** The host records an **order** in the same transaction that removes its own rows: from that commit the file is gone for the host, and the order survives a crash. The library then deletes in each store and marks the order done; `absent` is done, `locked` waits, and `permission_denied` waits with an alert. Done orders are kept. A name that has an order is never used again. An object that a listing finds under a done order is deleted again. An object that nobody knows stays, with an alert.

**Retiring a store** that is destroyed or given up: only a paused one. In one transaction of the host its open orders are closed as "store destroyed", and it stops being a target. Its name is never used again.

**One loop for each store, in one process, copies, repairs and deletes, one after the other.** So a late copy cannot bring back what a delete just removed.

### 7. The state is in the host's database

Unlike a log, the list of files cannot be made again from the stores: which message a file belongs to, and what was ordered to go. So **a file is recorded in the host's own transaction, together with its message.**

| | |
| --- | --- |
| **Interfaces** (in `keep`) | what the library reads and writes in the background: `copies.State`; the files not finished, or due to be read; the open orders; the token of a reserved row |
| **Not an interface** | reserving and recording a file, ordering a deletion and retiring a store: these are calls of the implementation that take the host's transaction |
| **Ready implementation** | the module `atoom.id/largefile/postgres` |
| **Migrations** | numbered SQL files inside that module, for a schema the host names, with a version table of their own. The host calls `Migrate`, or takes the script into its own tool; a start with other tables is refused. They go forward and keep the data, unlike `store/postgres`, whose tables can be filled again |

**The host notes the name before the upload.** It commits a **reserved** row with the name, size, hashes and first store. After the upload, its transaction turns that row into a recorded one, together with the message. A file is **stored** when the first store took it and that transaction is committed. So a crash in between leaves an object that is known, not one with an alert.

| | |
| --- | --- |
| Two uploads of one name | with the same size and hash both go on: the store writes the name once, and the other compares the bytes and succeeds too. Another size or hash is refused |
| Two names for one content | both are known; the one the host does not record is given up |
| A running upload | renews nothing. Its row stays however long it takes |
| **No time limit** | a row stays reserved until its file is recorded or somebody gives the name up. The library never does so by itself. It lists the rows with their age, the oldest first, and the host or a person decides about each |
| After a crash | the name stays reserved. The next try with the same bytes goes on with it; for other bytes it must be given up first |
| Given up | the reserved row is removed and the name is free; nothing is sent to the store. An object that landed all the same is found by the listing as one that nobody knows, and stays, with an alert |

Until 2026-12-29 this section gave each row a time that a running upload renewed. That would remove what a crash leaves by itself, but a slow upload could lose its name halfway, and without deletes it only saves a second upload of the same bytes. Deleting for good (step 4) needs an answer for an upload that still runs, and decides then.

Until the ready implementation is there (step 3), the host keeps this row itself.

### 8. What the kit holds a driver to

- A body that is shorter, longer or has another hash than said leaves nothing; so does a broken stream.
- Of any number of writers of one name exactly one wins, `Create` and `Commit` alike, and nothing replaces a file.
- A file much larger than a message goes in and comes out; ranges at the start, across pieces, at the end and past it.
- An unfinished upload is not seen; a resumed one holds what it said; a piece sent again is taken; a `Commit` with another list is refused.
- With no delete service every delete is refused. With it: absent is success, and a locked file stays readable and answers `locked`.
- Refusals carry no value of the request and no text of the backend.

Each driver's own tests add: the process is killed in the middle and what was acknowledged is there; memory stays bounded for a large file.

## Steps

| | What | Useful by itself | Size |
| --- | --- | --- | --- |
| 1 | the port with `Capabilities`, `Create`, `Read`, `Stat`, `List`; `fs` and `s3`; the kit; the store for `copies`, its largest speed, pausing, the pass that finds what is gone | large files go home and outside as streams, with words and reading back. A break starts the file again; up to 5 GiB | medium |
| 2 | reading in `keep`: pieces, another store in the middle, ranges | a host reads through it | small |
| 3 | `postgres` with reserved rows, the delete service, orders, repair, retiring a store | the whole life of a file | medium, the most care |
| 4 | `Begin`, `Part`, `Commit`, `Abort` | going on after a break; over 5 GiB | medium |
| 5 | the cache | a far store is cheap to read | small |

The order stays: deleting and repair come before going on after a break. Files of some GB would turn it.

## Built in step 1

[`largefile`](../../largefile/README.md), with [`fs`](../../largefile/fs/README.md), [`s3`](../../largefile/s3/README.md), the [kit](../../largefile/conformance/README.md) and [`keep`](../../largefile/keep/README.md), and the changes to [`copies`](../../blob/copies/README.md). Where the text above says more than is built, or says nothing:

- `Capabilities` says only the largest file. The bounds of a piece and whether an upload can be resumed come with step 4. No call of a later step is in the contract.
- `s3` has no program of its own: it is an instance `largefile-s3` of [`atoom-aws`](../../programs/aws/README.md) ([0072](0072-the-aws-drivers-are-one-program.md)).
- The largest file of `fs` is 5 GiB by default, that of one `Create` of `s3`; it can be set higher.
- The times are 30 s idle and 6 h for a whole upload, and 2 min idle for each write of a download.
- `Put` of the library sends the last bytes of a file only when its source has ended. A stream that is broken off after them could else still end well at the driver.
- A `409` of `PutObject` (another write of the name in flight) is `engine`, not `taken`: the other write may fail.
- Pausing needs no code in `keep`: the host ends a pass through its context and calls nothing more for that store.

## Built in step 2

[`keep.Reader`](../../largefile/keep/README.md#reading): reading from several stores, checked and as it is. Where the text above says nothing, or says it shorter:

- A checked read sends one `Read` for each piece, so no stream stays open while the caller takes the bytes.
- Each piece is asked of the nearest store first. A store that did not answer, has no such file or has another size is asked after the others for the rest of that read.
- A whole read with a wrong SHA-256 does not give out its last bytes, so also a caller that reads exactly the size sees the error. When every piece is right and the whole is not, the record is wrong and no store is reported.
- A file without piece hashes is read whole by the checked call too, proven only at its end.
- Failures go to a callback: store, path, offset, piece, and `wrong bytes`, `gone` or `unreachable`.

## Built in step 3, deleting

`LargeFileDeleteService` with `Delete`, and `locked`, in [the port](../../largefile/docs/largefile-port.md#deleting), [`fs`](../../largefile/fs/README.md#deleting), [`s3`](../../largefile/s3/README.md#deleting) and the [kit](../../largefile/conformance/README.md). Not built: `postgres`, orders, repair, retiring a store, and nothing in `keep`. Where the text above says more, or says nothing:

- A library serves it by `DeleteHandler()`, `atoom-largefile-fs` with `--allow-delete`, an instance of `atoom-aws` with `"allowDelete": true`.
- `atoom-aws` refuses `allowDelete` on a network listener: its allow list admits a caller to all that a listener serves, so the rule of section 1 would not hold. A network rule of its own for deleting is not built.
- **`fs` does not delete a file that has a second name on the disk,** and answers `engine`. Section 5 says "removes the name", section 1 says success only when the bytes are gone: after a process died between `link()` and the removal of the temporary name of a `Create`, both cannot be had without removing a name that the caller did not give. The one second name that `Delete` does remove is the data of an upload in pieces of that same file, left beside it in its directory.
- `fs` leaves empty directories.
- `s3` needs `s3:ListBucketVersions` and `s3:DeleteObjectVersion`, and `s3:GetObjectRetention` and `s3:GetObjectLegalHold` to say `locked`. It deletes one version a call, the versions before the delete markers, and stops at the first refusal. A version that another writer adds in the meantime stays, and the call is `engine`.
- For a store that keeps no versions the host says `unversioned`; `s3` then deletes by name, in one attempt, between two `HeadObject`, and refuses a bucket that answers with a version. It never chooses this by itself.
- The kit skips the case of `locked` for a driver that cannot lock a file.
- Tried against Amazon S3 on 2026-12-29, locks and missing rights too ([what](../../largefile/s3/README.md#tests)); no other server of its protocol was tried.

## Built in step 3, the state

[`postgres`](../../largefile/postgres/README.md) and, in `keep`, the [`Keeper`](../../largefile/keep/README.md#the-keeper), `Upload` and the interface `Files`, after [the design](../../largefile/docs/postgres-design.md). The kit of section 8 is unchanged.

**Where it differs from sections 6 and 7:**

- **A copy is replaced only with bytes that the caller has** (`Replace`), not from another store. It is deleted after the same call read it wrong twice, under a note in the database that is written before the delete; while a delete may still land nothing is uploaded under that name.
- **There is no one loop for each store.** Several processes may run one store: a mark has a revision, and a finding that is old is dropped. Nothing holds a turn.
- **`keep` does not use `copies.State`:** its state is the table of marks, behind `keep.Files`, and each call has a copier of its own.
- **A clock of a host that is ahead** writes no date later than the database's.

**Left:** deleting for good with its orders, retiring a store, repair from another store without the bytes in hand.

**Tried** against a real PostgreSQL in a container, with processes killed and stopped and with a random history of faults. The stores of those tests are in memory, behind the port's own services. `Replace` of a bad copy was also tried against Amazon S3 on 2026-12-29.

## Built in step 4

`Begin`, `Part`, `Commit` and `Abort` in [the port](../../largefile/docs/largefile-port.md#uploads-in-pieces), `fs`, `s3`, the kit, `keep` and `postgres` (migration 2), after [the design](../../largefile/docs/parts-design.md). Not released. Where the text above says it shorter, or says nothing:

- `Part` and `Commit` carry the path as well as the token.
- `largefile.PutPieces` reads the whole source, also the pieces it skips. It ends an upload only when the bytes do not fit the sums, not when reading fails.
- `keep.Upload` with `Resume` sends a file of two pieces or more in pieces; `postgres` keeps the token in the reserved row. The `Keeper` keeps the tokens of its own uploads in memory, and asks the mark again just before `Commit`.
- `fs` pieces are 5 MiB to 5 GiB, as those of S3. An unfinished upload stays until `Abort`, or until it is swept: by the program after 7 days without a write or a resume (`--unfinished-after`, 0 for never), in a Go process when the host calls `Sweep`. `s3` needs a lifecycle rule of the bucket for that.
- `keep.Store`, the store for `copies`, still sends by one `Create`: `copies` gives no piece hashes.

**Tried** against the fake of S3, with a process of `fs` and a host of `keep` and `postgres` killed at each step. Tried against Amazon S3 on 2026-12-30 ([what](../../largefile/s3/README.md#tests)), a file of 5,369,757,696 bytes among it: a delete of the name while an upload is open gives `409` to its completion, and an `Abort` while a part is on its way can leave that part and the upload. Still open: a role without `kms:Decrypt`, what the lifecycle rule does, Cloudflare R2 and other stores.

## Built in step 5

[`keep.Cache`](../../largefile/keep/README.md#reading), given to a `keep.Reader`, after [its design](../../largefile/docs/cache-design.md). Not released. It is used by the checked read of a file with piece hashes only. It takes no lock: two processes on one directory would hold more than its size.

## Measured

2026-12-28, the in-process road against a plain copy: x86-64 with `GOMAXPROCS=2`, an ext4 disk on an encrypted volume, a machine busy with other work. A file of 512 MiB, `fs`, three runs after the disk's cache had filled.

| | MB/s | Allocated | Allocations |
| --- | --- | --- | --- |
| a plain copy with a sync, 1 MiB at a time | 109 to 114 | 1 MiB | under 20 |
| the same with the SHA-256 | 100 to 124 | 1 MiB | under 20 |
| `Put` over `socket.InProcess` | 96 to 114 | 555 to 585 MiB | 23,000 (190,000 in one run) |
| reading the file, from the cache | 20,000 to 22,000 | 1 MiB | under 10 |
| `Open` over `socket.InProcess` | 2,700 to 2,900 | 535 MiB | 18,000 |

- **A write is bounded by the disk and the hash,** not by the road: `Put` is within a few percent of a copy that hashes.
- **A read costs the road:** about 0.35 ms of CPU time and one allocation of its size for each MiB. From a disk or over a network it is not seen; from the cache it is.
- **Memory stays bounded:** the allocations are garbage of one chunk after another. The heap grew by at most 29 MiB for a file of 256 MiB through `fs`, both ends in one process, and 21 MiB for 128 MiB through `s3`.

So no direct call beside the contract ([0009](0009-connectrpc-in-process.md)) is needed.

## Left out

- **A queue of work** in general: it needs a second product first.
- **Search,** and **sealing** itself.
- A receiver for large files that lets a machine only add.
- Links for a browser that go straight to a store; a copy inside one store; storing equal parts of two files once.
- Names with meaning, folders, metadata of a file: the host's database has them.

## Consequences

- A second port for bytes, with its own drivers and kit.
- A program that has a log and large files mounts both, under different prefixes. It must not give the delete service a prefix that holds a log.
- A host without PostgreSQL implements the interfaces, or waits.
- `copies` reads a source once to check it and once to send it. For a large file whose source is far this costs, and may get a setting.

## Not tried

On Amazon S3, a role without `kms:Decrypt` and what the lifecycle rule for incomplete uploads does; SHA-256 on parts and conditional completion on other S3-compatible stores (Cloudflare R2's compatibility page names the condition, not the part checksum); how a lock of each of them answers a delete, Amazon S3 apart; a small board. Step 1 of `s3` ran against a real bucket on 2026-12-29: the conformance kit passed, a second write under a name was refused, and a lock in compliance mode refused a delete.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| more calls on `blob` | one port | section 1 |
| a Go library with `io.Reader` and no contract | less code, no framing | 0009: no second road; a driver could not run apart with the credentials |
| one stream with an offset to resume | fewer calls | S3 takes parts, not an offset; the sender could not tell which bytes the store holds |
| unary calls with larger messages | no streams | memory for each piece, and every server's limit raised |
| no piece hashes, only the whole | a smaller record | a part cannot be proven, and a bad store is found only at the end |
| the driver reads the whole back at `Commit` on S3 | checked by the store side | reading from a store outside costs money and time; reading back has its own dates |
| a delete call on the same service, behind a setting | one service | one mistake in a rule opens it |
| the state in a file of the library, or in the stores | no database | a file and its message could disagree; a deletion could be lost |
| a row only for exceptions, and one cursor for each store | a small table | it needs one order of all files, and `copies` has lines. To be measured with the first large archive |
| a cache of whole files | simple | a range of a large file would fetch all of it |
