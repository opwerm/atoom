# largefile/s3

The Amazon S3 driver of the [large file port](../docs/largefile-port.md), over one bucket and key prefix ([record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). A Go host links it and mounts its handler in its own process; [`atoom-aws`](../../programs/aws/README.md) serves it on a socket. It passes the [conformance suite](../conformance/docs/suite.md).

| | |
| --- | --- |
| Go module | `atoom.id/largefile/s3` (requires the port, the common types and the AWS SDK for Go v2; no other driver) |
| Library | package `s3`: `New(Options)` takes an S3 client (`API`; `*s3.Client` is one), the bucket, a key prefix and, optionally, the largest file, a KMS key and the times; `Handler()` is the Connect handler, `DeleteHandler()` that of [deleting](#deleting) |
| Program | [`atoom-aws`](../../programs/aws/README.md), an instance with `"driver": "largefile-s3"`; settings `bucket` (required), `prefix`, `pathStyle`, `sseKmsKeyId`, `maxFileBytes`, `allowDelete`, `unversioned`, `uploadIdle`, `uploadMax`, `downloadIdle` (durations as `"30s"`) |

A writer needs `s3:PutObject` and `s3:GetObject` on the prefix's keys and `s3:ListBucket` on the bucket; a reader the last two. Without `s3:ListBucket` S3 answers 403 for a file that is not there, and the driver says `rule`. With a KMS key named, a writer also needs `kms:GenerateDataKey` and a reader `kms:Decrypt`. Without the delete service the driver never deletes, and needs no right to.

## Deleting

**Off unless asked for:** the setting `"allowDelete": true` of an instance, or in a Go process `DeleteHandler()` mounted beside `Handler()` ([the port](../docs/largefile-port.md#deleting)). `atoom-aws` refuses the setting on a network listener: every caller in its `allow` list could delete. So it is served on a UNIX socket only.

There are two ways, and the host chooses: the driver never finds out what the store keeps, and never goes from one way to the other after an error.

| | With versions (the default) | Without versions: `"unversioned": true`, `Options.Unversioned` |
| --- | --- | --- |
| For | Amazon S3, with versioning on, suspended or never set; a server of its protocol that answers `ListObjectVersions` | a server of S3's protocol that keeps no versions and has no such call, such as Cloudflare R2 by its documents |
| Calls | `ListObjectVersions`, `DeleteObject` of each version, `ListObjectVersions` | `HeadObject`, `DeleteObject` without a version, `HeadObject` |
| A lock | retention and legal hold of a version | a rule of the bucket, which the store names |
| Tried against a real server | Amazon S3 | Amazon S3, a bucket whose versioning was never set |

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

- **One `PutObject`,** with `If-None-Match: *`: of any number of writers exactly one wins. It takes at most **5 GiB**; more needs the upload in pieces, which is not built.
- **S3 checks the hash.** The SHA-256 of the file goes in `x-amz-checksum-sha256`, and S3 refuses bytes that do not have it. It also lets a bucket with a default retention of Object Lock take the write.
- **Passed through,** not held: the body is not signed (`UNSIGNED-PAYLOAD`), so it is read once. Its last bytes are sent only when the whole stream of the caller has been checked. Use HTTPS.
- **One attempt:** a stream cannot be sent again. No answer, a 5xx, and the `409` of a write of the same name in flight are `engine`, never `taken`; ask with `Stat`, or send again.
- **`absent` is proven.** Only `NoSuchKey`, or a 404 of `HeadObject` that a listing confirms: a missing bucket or a wrong endpoint is `engine`, never an empty store.
- **Wait 15 minutes after versioning is switched on for the first time,** before the first file. Until then S3 may answer `NoSuchKey` for a file that it has just taken ([Amazon's guide](https://docs.aws.amazon.com/AmazonS3/latest/userguide/manage-versioning-examples.html)), and the driver then says `absent`. Seen on 2026-12-29 in two of 25 runs of the kit within minutes of the switch: the files were there. After the 15 minutes, in none of 72.
- **Refusals and logs** hold no key, no bucket and no text of S3: the log has the call, the status and S3's error code.

`Stat` gives the SHA-256 that S3 keeps of the object. A time is S3's `Last-Modified`.

## Tests

`go test ./...` runs the driver through the real AWS SDK client against the in-memory S3 of [`blob/s3`](../../blob/s3/README.md)'s tests, run as a process behind a proxy that looks at the requests and answers some itself. `just conformance` runs the kit against `atoom-aws` over the same fake. The fake's versions, deletes and locks are written after S3's documents, and its mode without versions (`--no-versions`) after Cloudflare R2's; the rule of a bucket that locks is answered by the proxy. Nothing in the tests reaches AWS.

**Tried by hand against Amazon S3 on 2026-12-29,** in one new bucket: the kit, with deleting, in a bucket whose versioning was never set (both ways of deleting), on and suspended; retention in both modes and a legal hold (`locked`, and gone when they ended); a missing right (`rule`, with its name in the log); a rule of the bucket that leaves only the rights on keys that the table above names (those on the bucket were not taken away); and, with versioning on, `keep`'s `Replace` of a spoiled copy. **Not tried:** `Replace` in a bucket without versions, and another server of S3's protocol, such as Cloudflare R2.
