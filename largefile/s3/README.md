# largefile/s3

The Amazon S3 driver of the [large file port](../docs/largefile-port.md), over one bucket and key prefix ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). A Go host links it and mounts its handler in its own process; [`atoom-aws`](../../programs/aws/README.md) serves it on a socket. It passes the [conformance suite](../conformance/docs/suite.md).

| | |
| --- | --- |
| Go module | `atoom.id/largefile/s3` (requires the port, the common types and the AWS SDK for Go v2; no other driver) |
| Library | package `s3`: `New(Options)` takes an S3 client (`API`; `*s3.Client` is one), the bucket, a key prefix and, optionally, the largest file, a KMS key and the times; `Handler()` is the Connect handler, `DeleteHandler()` that of [deleting](#deleting) |
| Program | [`atoom-aws`](../../programs/aws/README.md), an instance with `"driver": "largefile-s3"`; settings `bucket` (required), `prefix`, `pathStyle`, `sseKmsKeyId`, `maxFileBytes`, `allowDelete`, `uploadIdle`, `uploadMax`, `downloadIdle` (durations as `"30s"`) |

A writer needs `s3:PutObject` and `s3:GetObject` on the prefix's keys and `s3:ListBucket` on the bucket; a reader the last two. Without `s3:ListBucket` S3 answers 403 for a file that is not there, and the driver says `rule`. With a KMS key named, a writer also needs `kms:GenerateDataKey` and a reader `kms:Decrypt`. Without the delete service the driver never deletes, and needs no right to.

## Deleting

**Off unless asked for:** the setting `"allowDelete": true` of an instance, or in a Go process `DeleteHandler()` mounted beside `Handler()` ([the port](../docs/largefile-port.md#deleting)). `atoom-aws` refuses the setting on a network listener: every caller in its `allow` list could delete. So it is served on a UNIX socket only.

| Right | On | What for |
| --- | --- | --- |
| `s3:ListBucketVersions` | the bucket | the versions of the key, before and after |
| `s3:DeleteObjectVersion` | the prefix's keys | deleting each of them, also the `null` one of a bucket without versions |
| `s3:GetObjectRetention`, `s3:GetObjectLegalHold` | the prefix's keys | after a `403` only: to tell a lock from a missing right |

Do not give `s3:BypassGovernanceRetention`: the driver never asks to pass a lock.

- **Every version of exactly this key** is deleted, delete markers too, page after page. A listing goes by prefix and gives longer keys too; only the whole key counts. A delete without a version would only hide the object, and is never sent.
- **Success** only when a listing afterwards finds none. A bucket without versions works the same way.
- **The versions go first, the markers last,** and the first refusal ends the call. So a name that a marker hid does not come back with an old version. Some versions can be gone when the call fails.
- **A lock and a missing right look alike.** After a `403` the driver asks the retention and the legal hold of that version. `locked` only when a retention has not ended or a hold is on; else `rule`, and the log names, once, the right that is missing.
- **Another writer in the middle:** only the versions that the first listing showed are deleted. One that appears after it stays, the call is `engine`, and the next call deletes it.
- A rule of the bucket or of its owner that refuses the delete for another reason is `rule` too.

## What it keeps

- **One `PutObject`,** with `If-None-Match: *`: of any number of writers exactly one wins. It takes at most **5 GiB**; more needs the upload in pieces, which is not built.
- **S3 checks the hash.** The SHA-256 of the file goes in `x-amz-checksum-sha256`, and S3 refuses bytes that do not have it. It also lets a bucket with a default retention of Object Lock take the write.
- **Passed through,** not held: the body is not signed (`UNSIGNED-PAYLOAD`), so it is read once. Its last bytes are sent only when the whole stream of the caller has been checked. Use HTTPS.
- **One attempt:** a stream cannot be sent again. No answer, a 5xx, and the `409` of a write of the same name in flight are `engine`, never `taken`; ask with `Stat`, or send again.
- **`absent` is proven.** Only `NoSuchKey`, or a 404 of `HeadObject` that a listing confirms: a missing bucket or a wrong endpoint is `engine`, never an empty store.
- **Refusals and logs** hold no key, no bucket and no text of S3: the log has the call, the status and S3's error code.

`Stat` gives the SHA-256 that S3 keeps of the object. A time is S3's `Last-Modified`.

## Tests

`go test ./...` runs the driver through the real AWS SDK client against the in-memory S3 of [`blob/s3`](../../blob/s3/README.md)'s tests, run as a process behind a proxy that looks at the requests and answers some itself. `just conformance` runs the kit against `atoom-aws` over the same fake. The fake's versions, deletes and locks are written after S3's documents. **Not tried against S3 itself or another server of its protocol,** deleting included: a server without `ListObjectVersions` cannot delete. Nothing in the tests reaches AWS.
