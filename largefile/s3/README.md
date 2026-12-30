# largefile/s3

The Amazon S3 driver of the [large file port](../docs/largefile-port.md), over one bucket and key prefix ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). A Go host links it and mounts its handler in its own process; [`atoom-aws`](../../programs/aws/README.md) serves it on a socket. It passes the [conformance suite](../conformance/docs/suite.md).

| | |
| --- | --- |
| Go module | `atoom.id/largefile/s3` (requires the port, the common types and the AWS SDK for Go v2; no other driver) |
| Library | package `s3`: `New(Options)` takes an S3 client (`API`; `*s3.Client` is one), the bucket, a key prefix and, optionally, the largest file, a KMS key and the times; `Handler()` is the Connect handler, `DeleteHandler()` that of [deleting](#deleting) |
| Program | [`atoom-aws`](../../programs/aws/README.md), an instance with `"driver": "largefile-s3"`; settings `bucket` (required), `prefix`, `pathStyle`, `sseKmsKeyId`, `maxFileBytes`, `maxUploadBytes`, `pieces`, `allowDelete`, `unversioned`, `uploadIdle`, `uploadMax`, `downloadIdle` (durations as `"30s"`) |

A writer needs `s3:PutObject` and `s3:GetObject` on the prefix's keys and `s3:ListBucket` on the bucket; a reader the last two. Without `s3:ListBucket` S3 answers 403 for a file that is not there, and the driver says `rule`. With a KMS key named, a writer also needs `kms:GenerateDataKey` and a reader `kms:Decrypt`. Without the delete service the driver never deletes, and needs no right to.

## Deleting

**Off unless asked for:** the setting `"allowDelete": true` of an instance, or in a Go process `DeleteHandler()` mounted beside `Handler()` ([the port](../docs/largefile-port.md#deleting)). `atoom-aws` refuses the setting on a network listener: every caller in its `allow` list could delete. So it is served on a UNIX socket only.

There are two ways, and the host chooses: the driver never finds out what the store keeps, and never goes from one way to the other after an error.

| | With versions (the default) | Without versions: `"unversioned": true`, `Options.Unversioned` |
| --- | --- | --- |
| For | Amazon S3, with versioning on, suspended or never set; a server of its protocol that answers `ListObjectVersions` | a server of S3's protocol that keeps no versions and has no such call, such as Cloudflare R2 by its documents |
| Calls | `ListObjectVersions`, `DeleteObject` of each version, `ListObjectVersions` | `HeadObject`, `DeleteObject` without a version, `HeadObject` |
| A lock | retention and legal hold of a version | a rule of the bucket, which the store names |
| Tried against a real server | Amazon S3 ([when and what](#tests)) | Amazon S3, a bucket whose versioning was never set |

The rights, in IAM's names:

| Way | Right | On | What for |
| --- | --- | --- | --- |
| with versions | `s3:ListBucketVersions` | the bucket | the versions of the key, before and after |
| with versions | `s3:DeleteObjectVersion` | the prefix's keys | deleting each of them, also the `null` one of a bucket without versions |
| with versions | `s3:GetObjectRetention`, `s3:GetObjectLegalHold` | the prefix's keys | after a `403` only: to tell a lock from a missing right |
| without | `s3:GetObject` | the prefix's keys | `HeadObject`, before and after |
| without | `s3:ListBucket` | the bucket | to prove a file absent |
| without | `s3:DeleteObject` | the prefix's keys | deleting the object |

A server that has its own kind of access key needs one that may read, list and delete in the bucket. Do not give `s3:BypassGovernanceRetention`: the driver never asks to pass a lock.

**On both ways:** a `409` with the code `ObjectLockedByBucketPolicy` is `locked`: the store itself names the lock. No other `409` is.

### With versions

- **Every version of exactly this key** is deleted, delete markers too, page after page. A listing goes by prefix and gives longer keys too; only the whole key counts. A delete without a version would only hide the object, and is never sent.
- **Success** only when a listing afterwards finds none. A bucket without versions works the same way.
- **The versions go first, the markers last,** and the first refusal ends the call. So a name that a marker hid does not come back with an old version. Some versions can be gone when the call fails.
- **A lock and a missing right look alike.** After a `403` the driver asks the retention and the legal hold of that version. `locked` only when a retention has not ended or a hold is on; else `rule`, and the log names, once, the right that is missing.
- **Another writer in the middle:** only the versions that the first listing showed are deleted. One that appears after it stays, the call is `engine`, and the next call deletes it.
- A rule of the bucket or of its owner that refuses the delete for another reason is `rule` too.
- **The `null` version is deleted in one attempt:** a later file of the same name has that id too, so a repeated request could remove it.

### Without versions

- **`HeadObject` first.** Absent, as `Stat` decides it, is success and nothing is sent. An answer with a version id (`null` too) or a delete marker says that the setting does not fit the bucket: nothing is deleted, the call is `engine`, and the log says so.
- **One `DeleteObject`,** without a version and in **one attempt**. A request with no answer can still be on its way, and would delete a later file of the same name. So a lost answer or a 5xx is `engine`, also when the object is gone. A later call can then succeed while that request is on its way: a host that gives a name once loses nothing by it.
- **An answer with a delete marker or a version id** is `engine`, never success: the delete only hid the object.
- **`HeadObject` again:** success only when the object is absent. Else another writer may have added it: `engine`.
- **A `403` is `rule`,** and the log names, once, `s3:DeleteObject`. Retention and legal hold are not asked: they belong to versions, and Amazon S3 has Object Lock only in a bucket with versions.
- **A server that gives no version headers** for a bucket that has versions would be found out only by the answer to the delete, after the object was hidden. Set `unversioned` only for a store that keeps none.

## What it keeps

- **One `PutObject`,** with `If-None-Match: *`: of any number of writers exactly one wins. It takes at most **5 GiB**; a larger file goes [in pieces](#in-pieces).
- **S3 checks the hash.** The SHA-256 of the file goes in `x-amz-checksum-sha256`, and S3 refuses bytes that do not have it. It also lets a bucket with a default retention of Object Lock take the write.
- **Passed through,** not held: the body is not signed (`UNSIGNED-PAYLOAD`), so it is read once. Its last bytes are sent only when the whole stream of the caller has been checked. Use HTTPS.
- **One attempt:** a stream cannot be sent again. No answer, a 5xx, and the `409` of a write of the same name in flight are `engine`, never `taken`; ask with `Stat`, or send again.
- **`absent` is proven.** Only `NoSuchKey`, or a 404 of `HeadObject` that a listing confirms: a missing bucket or a wrong endpoint is `engine`, never an empty store.
- **Wait 15 minutes after versioning is switched on for the first time,** before the first file. Until then S3 may answer `NoSuchKey` for a file that it has just taken ([Amazon's guide](https://docs.aws.amazon.com/AmazonS3/latest/userguide/manage-versioning-examples.html)), and the driver then says `absent`. Seen on 2026-12-29 in two of 25 runs of the kit within minutes of the switch: the files were there. After the 15 minutes, in none of 72.
- **Refusals and logs** hold no key, no bucket and no text of S3: the log has the call, the status and S3's error code.

`Stat` gives the SHA-256 that S3 keeps of the object. A time is S3's `Last-Modified`.

## In pieces

[The port's upload in pieces](../docs/largefile-port.md#uploads-in-pieces) is S3's multipart upload. A piece is 5 MiB to 5 GiB, a file at most `maxUploadBytes` (not set: `maxFileBytes` when that is set, else 5 TiB). The client of a Go host must also have the calls of `PartsAPI` (`*s3.Client` does), else the driver has no upload in pieces.

**The setting `pieces`** (`Options.Pieces`) turns them off or on. Not set, they are on, and **off with `unversioned`**: the completion of an upload keeps a file from being replaced only where the store honours `If-None-Match: *` on `CompleteMultipartUpload`, and a server of S3's protocol may ignore it. Before `"pieces": true` for such a server, try it on a bucket of no consequence: upload in pieces under a name, begin a second upload under the same name before the first is completed, complete the first, then the second. The second must be refused and the file must stay the first.

| Call | S3 |
| --- | --- |
| `Begin` | `HeadObject`; with a token `ListParts`; else `CreateMultipartUpload` with SHA-256 checksums |
| `Part` | `UploadPart` with `x-amz-checksum-sha256`, one attempt |
| `Commit` | `CompleteMultipartUpload` with `If-None-Match: *`, the checksum of each part and `x-amz-mp-object-size`, one attempt |
| `Abort` | `AbortMultipartUpload`, then `ListParts`: while parts are listed the abort is sent again, three times at most, and after that the call is `engine` |

- **S3 checks each part,** not the whole file: `Commit` says `PIECES`. `Stat` says no SHA-256 for such an object.
- **The token holds the upload's id** and what it was begun for; a token of another file starts a new upload.
- **The name is never replaced:** a name that was taken is `taken`.
- **S3's error code decides** about a completion, whatever the status, also an error inside a `200`. `ConditionalRequestConflict` (a write of the name in flight, or a delete of it since the upload began), `InvalidPart`, `InvalidPartOrder` and `EntityTooSmall` end the upload: the answer is `absent` for the token, and the next try begins anew. The driver aborts it; when that fails it only logs it, and the lifecycle rule below removes the parts. `OperationAborted` and anything else are `engine`, and the same upload is tried again.
- **Rights:** beside those above, a writer needs `s3:ListMultipartUploadParts` and `s3:AbortMultipartUpload`; with a KMS key also `kms:Decrypt`. A call refused for lack of one is `rule`, and the log names once what may be missing: `s3:PutObject, or kms:Decrypt with a KMS key`, `s3:ListMultipartUploadParts` or `s3:AbortMultipartUpload`. A [`Keeper`](../keep/README.md#uploads-in-pieces) then sends a file that one `Create` takes by one `Create`. An `Abort` by a role that may abort and may not list says `rule` although S3 did abort.
- **An `Abort` while a part is on its way** can leave that part and the upload; a second `Abort`, or the lifecycle rule, removes them (seen on 30 December 2026).
- **Set a lifecycle rule** that aborts incomplete multipart uploads after some days. The driver removes only what `Abort` names, and S3 keeps, and bills, the parts of an upload that nobody finishes.

## Tests

`go test ./...` runs the driver through the real AWS SDK client against the in-memory S3 of [`blob/s3`](../../blob/s3/README.md)'s tests, run as a process behind a proxy that looks at the requests and answers some itself. `just conformance` runs the kit against `atoom-aws` over the same fake. The fake's versions, deletes and locks are written after S3's documents, and its mode without versions (`--no-versions`) after Cloudflare R2's; the rule of a bucket that locks is answered by the proxy. Nothing in the tests reaches AWS.

**Tried by hand against Amazon S3 on 2026-12-29,** in one new bucket: the kit, with deleting, in a bucket whose versioning was never set (both ways of deleting), on and suspended; retention in both modes and a legal hold (`locked`, and gone when they ended); a missing right (`rule`, with its name in the log); a rule of the bucket that leaves only the rights on keys that the table above names (those on the bucket were not taken away); and, with versioning on, `keep`'s `Replace` of a spoiled copy.

**Uploads in pieces, tried against Amazon S3 on 30 December 2026** (`eu-west-1`, one new bucket, versioning never set and then on):

| What | S3 answered |
| --- | --- |
| the kit, without deleting, with versioning never set and on | 26 cases passed, 12 of them of pieces; the 6 of deleting skipped; one of its cases leaves an upload unfinished |
| a part with a wrong SHA-256 | `400 BadDigest`, the driver says `digest`; the part is not kept |
| `ListParts`, in pages too | the SHA-256, size and ETag of each part |
| the completed object | a composite checksum; `Stat` gives no SHA-256 |
| a completion of a name that is taken, and two completions at once, 8 times | `412`; one of the two wins. No `409` came of this |
| a wrong `x-amz-mp-object-size` | `400 InvalidRequest`, no object; the driver says `engine` |
| a delete of the name while an upload was open, also of a name that held nothing, with versioning never set and on | `409 ConditionalRequestConflict` to the completion; `absent`, and the next try succeeded, also for a role that may not abort |
| the same completion sent again, with versioning never set and on | `200` |
| the sending process killed with `SIGKILL` | the next one sent only the missing pieces |
| an `Abort` while a part of 16 MiB was half sent | `200` to both; the upload was still listed with that part 15 s later, and a second `Abort` removed both |
| a role without `s3:ListMultipartUploadParts` | `rule`; a `Keeper` sent the file by one `Create`, with one alert |
| a role without `s3:AbortMultipartUpload` | `rule` to `Abort`; an upload still completes |
| SSE-KMS with the key `aws/s3`, full rights | works; a composite checksum, no SHA-256 from `Stat` |
| 5,369,757,696 bytes in 641 pieces of 8 MiB | up in 80 s and back in 80 s, the SHA-256 right, at most 65 MiB of memory |

**Not tried:** a role without `kms:Decrypt`; what the lifecycle rule does; a suspended versioning with pieces; an error inside a `200`; and another server of S3's protocol, such as Cloudflare R2.
