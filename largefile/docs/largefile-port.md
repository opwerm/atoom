# The large file port

`atoom.largefile.v1alpha1.LargeFileService`, and `LargeFileDeleteService` for [deleting](#deleting) ([proto](../proto/atoom/largefile/v1alpha1/largefile.proto), [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). A driver passes [the conformance suite](../conformance/docs/suite.md).

| Call | What it does |
| --- | --- |
| `Capabilities` | the largest file of one `Create`; for [uploads in pieces](#uploads-in-pieces) the bounds of a piece, the most pieces, the largest file and whether an upload can be resumed |
| `Create` | a stream: the header (path, size, SHA-256), then chunks. Writes when the name is free |
| `Begin`, `Part`, `Commit`, `Abort` | [an upload in pieces](#uploads-in-pieces) |
| `Read` | path, offset and length (0: to the end). The answers: the size of the whole file, then chunks of the range |
| `Stat` | the size, the time, and the hash the store itself has checked, when it keeps one (`fs` keeps none) |
| `List` | names under a prefix with size and time, in byte order, one page at a time (1,000 by default, at most 10,000) |

A page token of `List` is good only with the same question it came from.

## A file

- **It is written once.** A file is never replaced; there is no rename and no append, and only the [delete service](#deleting) removes one. Of any number of writers of one name exactly one wins.
- **The host says what it is before it sends it:** name, size and the SHA-256 of the bytes as they are stored. The port never sees a key, and never the hash of readable content. `largefile.NewHasher` gives the size, the hash and the hashes of the pieces in one pass; the pieces are 8 MiB, or more for a file of over 10,000 of them (`PieceSize`). `Create` sends no piece hashes; an upload in pieces does.
- **All or nothing.** A stream that breaks, ends short, runs long or has another hash than said leaves nothing, and no temporary name is listed. `Put` sends the last bytes only when its source has ended, so a source that fails leaves nothing too.
- **A path** is a path of the blob port: segments joined by `/`, none empty, none starting with a dot, no NUL, at most 255 bytes a segment, 32 segments and 1024 bytes. A name should be random and say nothing.

## Uploads in pieces

For a file that is too large for one `Create`, or whose upload should go on after a break. A driver without them answers `unimplemented`, and its `Capabilities` says 0 pieces. The design is in [parts-design.md](parts-design.md).

| Call | What it does |
| --- | --- |
| `Begin` | path, size, SHA-256, piece size and a token, or none. Goes on with the upload of the token when the store holds one of exactly this file, else starts one. Answers the token to use and the pieces already held |
| `Part` | a stream: path, token, number (from 1), size and SHA-256 of the piece, then its bytes. A piece sent again replaces the held one |
| `Commit` | the hashes of all pieces, in order. The file gets its name when the store holds exactly these and the name is free. It says `WHOLE` when the store checked the hash of the whole file, `PIECES` when it checked each piece |
| `Abort` | ends an upload and removes what it held. No such upload is no error |

- **Nothing is seen before `Commit`,** and no call here replaces or removes a file.
- **Every piece but the last has the size of `Begin`,** within the bounds of `Capabilities`.
- **A token** is at most 2,048 bytes, belongs to one driver and one path, and is not a secret. A token the store does not know is `absent`, also under another path than its own: send again from `Begin`.
- **A `Commit` that ran beside another write of the name** may be answered `absent` instead of `taken`: the store ended the upload, as S3 does with its 409. Asking again with `Begin` then answers `taken` when the other write got the name.
- **The sender checks the whole.** `largefile.PutPieces` reads the whole source, also the pieces it does not send, and commits only when every piece and the whole have the hashes it was given. A held piece with another hash is sent again. A source that fails leaves the upload, so it goes on next time; a source with other bytes ends it (`ErrDigest`).

## Deleting

| Call of `LargeFileDeleteService` | What it does |
| --- | --- |
| `Delete` | one path. It succeeds only when the bytes are gone, or were not there |

**It is a service of its own, and off by default in every shape.** A driver's library serves it only when the host asks for that handler by a call of its own (`DeleteHandler`), and a program only when its flag or setting says so. The handler of `LargeFileService` never answers it, so a host that mounts only that one gets `unimplemented` (not found over HTTP). A rule that admits a caller to the first service by its name admits nothing of this one.

- **One name.** A delete removes the file of exactly this path: never a longer name, a directory or a file behind a link.
- **Success** says the bytes are gone or were not there; so a delete can be sent again. Any other answer says nothing is known to be gone, and part of it may be: ask again.
- **Success also says that no attempt of this call is still on its way,** in every driver. A driver that asks a store over a network sends a delete that names only the file, not one version of it, once: a request without an answer can arrive later and remove a new file of the same name. So a lost answer is a failure, also when the file is found gone. It says nothing of an earlier call: one that failed may still be on its way when a later one succeeds.
- **`locked`** (`failed_precondition`) says that a lock of the store is proven to hold the file: ask again later. A driver never passes a lock. When a refusal cannot be told from a missing right, it is `rule`.
- **A name can be written again** after a delete, at the port's level. A host that keeps a list of files does not do that: it gives a name once.
- **A delete does not stop a write.** A file that gets the name while a delete runs may stay, whatever the delete answers, or be the one that is deleted. A host that must know orders the two itself.

## Streams

The service is used in one process too ([record 0009](../../docs/decisions/0009-connectrpc-in-process.md)): a Go host mounts a driver's handler over `socket.InProcess`.

- Chunks are 1 MiB; a message of a request is at most 4 MiB. The stream has no bound of its own, so a file of any size passes with one chunk in memory on each side.
- Nothing is compressed.
- **Time:** an upload is bounded by an idle time (30 s) and a largest time (6 h; a shorter timeout of the caller counts), a download by an idle time for each write (2 min). The driver is given them. A host sets no default deadline on these calls.
- `Read` gives the size first. A reader must see the size and then exactly the bytes of the range; `largefile.Open` fails when the stream ends before. It checks no hash: a caller that reads a whole file compares it with what it recorded.

## Refusals

A refusal is a Connect error with the `atoom.common.v1alpha1.Refusal` detail. It holds no path, no value of the request and no text of a backend, and neither does a driver's log.

| Reason | Code | Meaning |
| --- | --- | --- |
| `path` | `invalid_argument` | a path, a prefix or a page token that is not acceptable, or that the store cannot hold (a file where a directory would be) |
| `schema` | `invalid_argument` | a wrong request: a chunk before the header, two headers, a hash that is not 32 bytes |
| `bound` | `invalid_argument` | a file over the largest the driver takes |
| `bound` | `out_of_range` | an offset past the end of the file (at the end: no bytes, and no error) |
| `digest` | `invalid_argument` | the bytes do not have the size and the hash that were said |
| `taken` | `already_exists` | the name holds a file |
| `absent` | `not_found` | no file of that name; with the field `token`, no upload of that token |
| `locked` | `failed_precondition` | `Delete`: a lock of the store holds the file |
| `rule` | `permission_denied` | the driver may not do it |
| `engine` | `unavailable` | the backend failed, or the outcome is not known. Ask with `Stat`, or send again |

`taken` says only that the name holds something. A sender that counts copies reads the file and compares.

## For a driver

Implement `largefile.Backend` and serve it with `largefile.NewHandler`: it checks paths, sizes and ranges, verifies the stream, applies the times and keeps refusals and logs clean. A store that can delete implements `largefile.Deleter` too and is served with `largefile.NewDeleteHandler`, behind a call of the driver's own. `Create` gets a reader that hands out the last bytes only when the stream has ended with exactly the size and the hash of the header: a backend that reads to the end holds the file that was said, and one that gets an error keeps nothing.
