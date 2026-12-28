# The large file port

`atoom.largefile.v1alpha1.LargeFileService` ([proto](../proto/atoom/largefile/v1alpha1/largefile.proto), [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). A driver passes [the conformance suite](../conformance/docs/suite.md).

| Call | What it does |
| --- | --- |
| `Capabilities` | the largest file of one `Create` |
| `Create` | a stream: the header (path, size, SHA-256), then chunks. Writes when the name is free |
| `Read` | path, offset and length (0: to the end). The answers: the size of the whole file, then chunks of the range |
| `Stat` | the size, the time, and the hash the store itself has checked, when it keeps one (`fs` keeps none) |
| `List` | names under a prefix with size and time, in byte order, one page at a time (1,000 by default, at most 10,000) |

## A file

- **It is written once.** A file is never replaced; there is no rename, no append and no delete. Of any number of writers of one name exactly one wins.
- **The host says what it is before it sends it:** name, size and the SHA-256 of the bytes as they are stored. The port never sees a key, and never the hash of readable content. `largefile.NewHasher` gives the size, the hash and the hashes of the pieces in one pass; the pieces are 8 MiB, or more for a file of over 10,000 of them (`PieceSize`). Step 1 sends no piece hashes: a host records them for later.
- **All or nothing.** A stream that breaks, ends short, runs long or has another hash than said leaves nothing, and no temporary name is listed. `Put` sends the last bytes only when its source has ended, so a source that fails leaves nothing too.
- **A path** is a path of the blob port: segments joined by `/`, none empty, none starting with a dot, no NUL, at most 255 bytes a segment, 32 segments and 1024 bytes. A name should be random and say nothing.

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
| `absent` | `not_found` | no file of that name |
| `rule` | `permission_denied` | the driver may not do it |
| `engine` | `unavailable` | the backend failed, or the outcome is not known. Ask with `Stat`, or send again |

`taken` says only that the name holds something. A sender that counts copies reads the file and compares.

## For a driver

Implement `largefile.Backend` and serve it with `largefile.NewHandler`: it checks paths, sizes and ranges, verifies the stream, applies the times and keeps refusals and logs clean. `Create` gets a reader that hands out the last bytes only when the stream has ended with exactly the size and the hash of the header: a backend that reads to the end holds the file that was said, and one that gets an error keeps nothing.
