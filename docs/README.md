# Documentation

The entry point to the documents of atoom. The [root README](../README.md) says what atoom is. This page lists where each document is.

## The repository

- [Architecture](architecture.md): the layout of the repository, the kinds of thing in it and the dependency rules.
- [Packages, images and tarballs](packages.md): every driver in every form it is released in, Lambda included.
- [Installation shapes](installation-shapes.md): what is tested on one machine, on three boards, in containers and on Lambda, and what is not.
- [Releasing](release.md): how a release is made, step by step.
- [Upgrading](upgrading.md): what each release asks of you when you move to it.
- [The security repairs of 0.38.0, 0.40.1, 0.42.0 and 0.46.0](security-0.38-0.42.md): who was touched in `seal` and `token`, what to do and what stays possible.
- [Provenance](provenance.md): where the code and the documents came from.

## Shared rules

- [The socket guard](socket-guard.md): how every thin main guards its UNIX socket.
- [The call context](call-context.md): the deadline and the correlation id that every client of a port sends and every thin main hands down.

## Plan and decisions

- [The plan](plan.md): what is built, and the steps that come next.
- [Decision records](decisions/README.md): what was decided and why, one record each.
- [Archive](archive/README.md): the extraction plan, as history.

## Ports

Each port page says what the port abstracts, its contract and what its kit proves.

- [key](../key/docs/key-port.md): private keys: sign, agree, attest.
- [store](../store/docs/store-port.md): items with versions, expiry, indexes and a change log.
- [source](../source/docs/source-port.md): named values and their bytes.
- [blob](../blob/docs/blob-port.md): write-once objects and conditional pointers.
- [large file](../largefile/docs/largefile-port.md): large files written once, put and read as streams.
- [transport](../transport/docs/transport-port.md): a durable ordered queue.
- [index](../index/docs/index-port.md): a search index of an append-only log.
- [search](../search/docs/search-port.md): full-text search over documents that change, with fields, filters and counts.
- [destination](../destination/docs/destination-port.md): where a published document goes.
- [convert](../convert/docs/convert-port.md): a file in, its text out.
- [describe](../describe/docs/describe-port.md): a picture in, a description of it for search out.
- [embed](../embed/docs/embed-port.md): texts in, a vector for each out.
- [rerank](../rerank/docs/rerank-port.md): a question and candidate texts in, a score for each out.
- [notify](../notify/docs/notify-port.md): a short notice of a configured sentence.
- [ask](../ask/docs/ask-port.md): a question with fixed answers and one answer.

## Libraries

- [directory](../directory/docs/directory-port.md): the port for reading a company directory, with its drivers [google](../directory/google/README.md), [entra](../directory/entra/README.md) and [memory](../directory/memory/README.md).

## Blocks

Each block page says what the block is built from and what its contract guarantees.

- [seal](../blocks/seal/docs/seal-block.md): data keys per purpose and scope, sealing, keyed hashes and signing.
- [token](../blocks/token/docs/token-block.md): compact JWS signed by purpose, with a rotation ring of keys.
- [state](../blocks/state/docs/state-block.md): a registry of kinds that each product declares.

## Drivers

Each driver has a README and a docs folder.

| Port | Driver | README | Docs folder |
| --- | --- | --- | --- |
| key | software | [README](../key/software/README.md) | [docs](../key/software/docs/) |
| key | yubikeypiv | [README](../key/yubikeypiv/README.md) | [docs](../key/yubikeypiv/docs/) |
| key | awskms | [README](../key/awskms/README.md) | [docs](../key/awskms/docs/) |
| key | openbao | [README](../key/openbao/README.md) | [record 0094](decisions/0094-a-key-driver-over-openbao-transit.md) |
| key | service | [README](../key/service/README.md) | [record 0083](decisions/0083-the-root-of-an-installation-without-a-cloud-key-service.md) |
| key | yubikey | [README](../key/yubikey/README.md) | [docs](../key/yubikey/docs/) |
| store | rqlite | [README](../store/rqlite/README.md) | [docs](../store/rqlite/docs/) |
| store | memory | [README](../store/memory/README.md) (Go and Rust) | [docs](../store/memory/docs/) |
| store | dynamodb | [README](../store/dynamodb/README.md) | [docs](../store/dynamodb/docs/) |
| store | postgres | [README](../store/postgres/README.md) | [docs](../store/postgres/docs/) |
| source | file | [README](../source/file/README.md) | [docs](../source/file/docs/) |
| source | credential | [README](../source/credential/README.md) | [docs](../source/credential/docs/) |
| source | appconfig | [README](../source/appconfig/README.md) | [docs](../source/appconfig/docs/) |
| source | ssm | [README](../source/ssm/README.md) | [docs](../source/ssm/docs/) |
| blob | copies | [README](../blob/copies/README.md) | |
| blob | fs | [README](../blob/fs/README.md) | [docs](../blob/fs/docs/) |
| blob | fsdir | [README](../blob/fsdir/README.md) | [docs](../blob/fsdir/docs/) |
| blob | fsreadonly | [README](../blob/fsreadonly/README.md) | [docs](../blob/fsreadonly/docs/) |
| blob | receiver | [README](../blob/receiver/README.md) | |
| blob | s3 | [README](../blob/s3/README.md) | [docs](../blob/s3/docs/) |
| largefile | fs | [README](../largefile/fs/README.md) | none |
| largefile | keep | [README](../largefile/keep/README.md) | |
| largefile | s3 | [README](../largefile/s3/README.md) | none |
| transport | spool | [README](../transport/spool/README.md) | [docs](../transport/spool/docs/) |
| transport | nats | [README](../transport/nats/README.md) | [docs](../transport/nats/docs/) |
| transport | sqs | [README](../transport/sqs/README.md) | [docs](../transport/sqs/docs/) |
| index | sqlite | [README](../index/sqlite/README.md) | [docs](../index/sqlite/docs/) |
| search | sqlite | [README](../search/sqlite/README.md) | [docs](../search/sqlite/docs/) |
| search | postgres | [README](../search/postgres/README.md) | [docs](../search/postgres/docs/) |
| destination | dir | [README](../destination/dir/README.md) | [docs](../destination/dir/docs/) |
| convert | pdf | [README](../convert/pdf/README.md) | none |
| convert | office | [README](../convert/office/README.md) | none |
| convert | scan-openai | [README](../convert/scan-openai/README.md) | none |
| convert | scan-blocks | [README](../convert/scan-blocks/README.md) | none |
| describe | openai | [README](../describe/openai/README.md) | none |
| embed | openai | [README](../embed/openai/README.md) | none |
| rerank | openai | [README](../rerank/openai/README.md) | none |
| transcribe | openai | [README](../transcribe/openai/README.md) | none |
| notify | mail | [README](../notify/mail/README.md) | none |
| notify | telegram | [README](../notify/telegram/README.md) | none |
| ask | telegram | [README](../ask/telegram/README.md) | none |

## Shared libraries

- [model](../model/README.md): what the drivers of AI tasks share when they ask a model.
- [common](../common/README.md): the types every port speaks; [docs](../common/docs/).
- [socket](../socket/README.md): the socket host and its guard; [docs](../socket/docs/).
- [key/sealed](../key/sealed/README.md): a program opens its sealed keys once, at its start.
- [driver](../driver/README.md): the registry that binds drivers by name; [docs](../driver/docs/).
- [policy](../policy/README.md): the policy bundle and its loader; [docs](../policy/docs/).
- [strictjson](../strictjson/README.md): the strict JSON reader of a config document; [docs](../strictjson/docs/).

## Changes

- [Changelog](../CHANGELOG.md): what changed in each release, and what is on `master` since.
