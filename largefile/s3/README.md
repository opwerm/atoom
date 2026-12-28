# largefile/s3

The Amazon S3 driver of the [large file port](../docs/largefile-port.md), over one bucket and key prefix ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). A Go host links it and mounts its handler in its own process; [`atoom-aws`](../../programs/aws/README.md) serves it on a socket. It passes the [conformance suite](../conformance/docs/suite.md).

| | |
| --- | --- |
| Go module | `atoom.id/largefile/s3` (requires the port, the common types and the AWS SDK for Go v2; no other driver) |
| Library | package `s3`: `New(Options)` takes an S3 client (`API`; `*s3.Client` is one), the bucket, a key prefix and, optionally, the largest file, a KMS key and the times; `Handler()` is the Connect handler |
| Program | [`atoom-aws`](../../programs/aws/README.md), an instance with `"driver": "largefile-s3"`; settings `bucket` (required), `prefix`, `pathStyle`, `sseKmsKeyId`, `maxFileBytes`, `uploadIdle`, `uploadMax`, `downloadIdle` (durations as `"30s"`) |

A writer needs `s3:PutObject` and `s3:GetObject` on the prefix's keys and `s3:ListBucket` on the bucket; a reader the last two. Without `s3:ListBucket` S3 answers 403 for a file that is not there, and the driver says `rule`. With a KMS key named, a writer also needs `kms:GenerateDataKey` and a reader `kms:Decrypt`. The driver never deletes.

## What it keeps

- **One `PutObject`,** with `If-None-Match: *`: of any number of writers exactly one wins. It takes at most **5 GiB**; more needs the upload in pieces, which is not built.
- **S3 checks the hash.** The SHA-256 of the file goes in `x-amz-checksum-sha256`, and S3 refuses bytes that do not have it. It also lets a bucket with a default retention of Object Lock take the write.
- **Passed through,** not held: the body is not signed (`UNSIGNED-PAYLOAD`), so it is read once. Its last bytes are sent only when the whole stream of the caller has been checked. Use HTTPS.
- **One attempt:** a stream cannot be sent again. No answer, a 5xx, and the `409` of a write of the same name in flight are `engine`, never `taken`; ask with `Stat`, or send again.
- **`absent` is proven.** Only `NoSuchKey`, or a 404 of `HeadObject` that a listing confirms: a missing bucket or a wrong endpoint is `engine`, never an empty store.
- **Refusals and logs** hold no key, no bucket and no text of S3: the log has the call, the status and S3's error code.

`Stat` gives the SHA-256 that S3 keeps of the object. A time is S3's `Last-Modified`.

## Tests

`go test ./...` runs the driver through the real AWS SDK client against the in-memory S3 of [`blob/s3`](../../blob/s3/README.md)'s tests, run as a process behind a proxy that looks at the requests and answers some itself. `just conformance` runs the kit against `atoom-aws` over the same fake. **Not tried against S3 itself or another server of its protocol.** Nothing in the tests reaches AWS.
