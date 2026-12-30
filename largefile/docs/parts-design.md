# Upload in pieces

The design of step 4 of [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md): `Begin`, `Part`, `Commit` and `Abort`, so that an upload goes on after a break and a file may be over 5 GiB.

## The rule above all others

**No call here deletes or overwrites a file.** `Commit` gives a name to a file only when the name is free (`link()`, `If-None-Match: *`). `Abort` and every clean-up touch only what has no name of the port.

## The calls

Additive to `LargeFileService`; the path of a call is checked as of every other call.

| Call | Request | Answer |
| --- | --- | --- |
| `Begin` | path, size (at least 1), SHA-256, piece bytes, token or none | token, the pieces the store holds (number, SHA-256) |
| `Part` | a stream: header (path, token, number from 1, size, SHA-256), then chunks | nothing: the piece is held |
| `Commit` | path, token, the SHA-256 of every piece in order | what the store checked itself: the whole, or the pieces |
| `Abort` | path, token | nothing: the upload is ended, or was not there. S3 may keep a part that was on its way, so the driver lists the parts after an abort and aborts again, three times at most. A part that lands after that stays with its upload, until another `Abort` or the lifecycle rule |

- **Every piece but the last has the piece bytes of `Begin`**; the last has the rest. There are at most 10,000.
- **The token is opaque and belongs to one path.** One that the store does not know, or that was made for another size, hash or piece size, starts a new upload at `Begin`; at `Part` and `Commit` it is `absent` with the field `token`.
- `Begin` of a name that holds a file is `taken`. So is `Commit`.
- A `Part` whose bytes do not have the size and the hash of its header is `digest` and is not held. A piece sent again is taken.
- `Commit` with another list than the store holds, a piece missing included, is `digest`.
- `Capabilities` says in addition: the smallest and largest piece, the most pieces, the largest file in pieces, and whether an upload can be resumed. All zero: the driver has no upload in pieces, and the four calls are `unimplemented`.

## The sender

`largefile.PutPieces` gets the `Sums` of the file and a reader from its start. It reads **everything**, also the pieces that the store holds, hashes each piece against the host's list and the whole against the record, and only then calls `Commit`. A piece that the store holds with another hash is sent again. A source that does not fit the sums is an `Abort`; a source or a store that fails is not, so the next try goes on. One chunk of 1 MiB is in memory.

## The state in a driver

**`fs`.** In the directory of the name: `.up-<32 hex>`, the data, sparse, and `.up-<32 hex>.state`, a header (size, piece bytes, SHA-256, SHA-256 of the path: a token of another path names nothing) and one record of a fixed size for each piece noted, with a checksum, so that a half-written one is ignored. No path of the port starts with a dot. A piece is written at its place, the data synced, then its record appended and synced. Before a held piece is written with other bytes its record is taken back first. So **a noted piece is on disk**. `Part`, `Commit`, `Abort` and the sweep hold a lock of the state file, one at a time; a second one is `engine`, for the caller to try again. `Commit` reads the whole data, compares each piece and the whole (it says "the whole"), syncs, links to the name, **syncs the directories**, removes the two names and syncs the directory again. The sync between the link and the removal is the important one: the upload goes only when the name is on disk. A piece that reads wrong has its record taken back. `Begin` of a held upload renews the state's time under the lock. A state takes 40,000 records from `Part`; after that `Part` is `rule`, and `Begin` starts a new upload. A root that is not there is `engine`, never "no such upload".

**`s3`.** A multipart upload. Nothing is kept beside it: the token is the size, the piece bytes, the SHA-256 and the upload id. `Part` is `UploadPart` with the piece's SHA-256, one attempt, the body passed through. `Begin` and `Commit` ask `ListParts`; a part counts when it has a checksum and the size of its place. `Commit` is `CompleteMultipartUpload` with `If-None-Match: *`, the size of the object and the checksum of each part, one attempt; it says "the pieces". The error code decides, whatever the status, also inside a `200`: `ConditionalRequestConflict`, `InvalidPart`, `InvalidPartOrder` and `EntityTooSmall` end the upload, which is aborted as far as the store lets that: the answer is `absent` for the token whatever the abort says, and the next try starts again; `PreconditionFailed` is `taken`; the rest is tried again. Bounds: pieces of 5 MiB to 5 GiB, 10,000 of them, a file of at most 5 TiB. Pieces are a setting, off by default for a store without versions, which may ignore the condition.

## Where the token lies

In the host's **reserved row**, for one store: two columns, added by migration 2 of `largefile/postgres`, behind the interface `keep.Tokens`. It is written after `Begin` and before the first piece. `Record` clears it; `GiveUp` removes it with the row. A reserved name has no time limit, so the token stays as long as the row. For the upload of a `Keeper` (a recorded file, to another store, or a replacement) there is no row: the token is kept in memory. A lost token costs a second upload and nothing else.

`keep.Upload` sends in pieces when it has tokens and the file has two pieces or more, or when the file is over the largest of one `Create`; else it sends one `Create`, which S3 checks whole. A `Keeper` whose store refuses an upload in pieces by a rule [falls back to one `Create`](../keep/README.md#uploads-in-pieces) for every file that one takes.

## Crash points

| Killed | What is left | Who cleans it up |
| --- | --- | --- |
| in `Begin`, or before the token is saved | an upload with no piece | by age |
| in `Part`, before the piece is noted | the upload, without this piece | the next try sends it |
| between pieces, or before `Commit` | the upload | the next try goes on, or by age |
| in `fs` after the link, before the two names are removed | the file under its name, with a second name | `Commit` or `Abort` with that token (`Begin` says `taken`, and the library then aborts), `Delete` of the file, which removes the upload's name with it, or by age |
| after `Commit`, before the host records | the file; the name stays reserved | the next try hears `taken`, compares and records |

**By age.** An unfinished upload is never read or listed. `fs` removes one that nothing wrote to or resumed for a time (`Sweep` in a Go process, which the host calls or not; `--unfinished-after` of the program, 7 days when not given, 0 for never). For `s3` it is a lifecycle rule of the bucket that ends incomplete multipart uploads.

## With Replace, Delete and the wait

- **A delete removes no upload.** It names a file, and an unfinished upload is none. In `fs` a `Commit` after it makes the file, with checked bytes. S3 refuses to complete an upload that was begun before a delete of its name succeeded (`409`): the upload starts anew. So `Replace` begins a new upload after its own delete.
- **A delete that is still under way must not hit what `Commit` makes.** `Replace` uploads only when no delete can still land. An upload in pieces can run for hours, so the keeper asks the mark **again just before `Commit`**, and before a `Create`'s stream as it does now: while a delete has no answer it gets a `*WaitError`, the pieces stay, and the next call goes on. A delete that is sent after that question needs a copy that was read as bad under the name, and then `Commit` is refused as `taken` unless the delete has already taken that copy away. What stays open is what the [state design](postgres-design.md#3-replace) names already: a store that loses a bad copy by itself while its delete travels.
- A `Commit` without an answer can land late. It only adds right bytes under a free name.

## Files over 5 GiB

The piece size is `largefile.PieceSize`: 8 MiB up to 80 GiB, then larger. A host records the pieces; a file recorded without them can only go by one `Create`. `fs` reads the whole file at `Commit`, so the caller's time for `Commit` grows with the size. Reading back and `Replace` compare a copy by reading it, since S3 keeps no SHA-256 of the whole for a multipart object.

## Where the record is read the safe way

| The record | Here | Why |
| --- | --- | --- |
| `Part(token, …)`, `Commit(token, list)` carry no path | they carry it | the service checks a path, and a token of one path opens nothing of another |
| "The token is kept in the file's reserved row" | so for the first upload; a keeper's uploads keep it in memory | a recorded file has no reserved row |
| section 4: a source that changed is an `Abort` | only when the bytes do not fit the sums, not when reading fails | a broken read must not throw away what is there |

## Tests

The kit: the capabilities; a file in pieces in and out; an unfinished upload not seen; a resumed one holds what it said; a piece sent again; a wrong piece not held; `Commit` with another list or a piece missing; a new upload for an unknown token; `Abort`; of many commits and creates of one name exactly one wins; requests that are wrong. `fs`: a process killed with SIGKILL at each point, the sweep, a damaged piece on disk, the lock. `s3` against the fake: each part with its checksum, the condition on completion, `409`, a lost answer, a wrong token. The sender: a changed source, a broken source. `keep` and `postgres`: the host killed at each point, the token saved and cleared, the wait before `Commit`, the migration.

## Against real S3

Shown on Amazon S3 on 30 December 2026 ([what](../s3/README.md#tests)): `UploadPart` refuses a wrong SHA-256; `ListParts` gives the checksum of each part; `If-None-Match` on completion refuses a taken name with `412`; a delete of the name while an upload is open gives `409` to the completion, and a new upload succeeds; a wrong `x-amz-mp-object-size` is refused; the missing rights `s3:ListMultipartUploadParts` and `s3:AbortMultipartUpload`; SSE-KMS with the key `aws/s3`; an `Abort` while a part is on its way can leave that part.

**Still open:** a role without `kms:Decrypt`; what the lifecycle rule for incomplete uploads does; Cloudflare R2 and other servers of S3's protocol.
