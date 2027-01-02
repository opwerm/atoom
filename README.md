# atoom

> **The name.** *atoom* is Dutch for "atom" (plural *atomen*): the small building block each library here is. Pronounced /aːˈtoːm/, roughly "ah-TOHM". [Hear it](https://commons.wikimedia.org/wiki/File:Nl-atoom.ogg) · [Wiktionary](https://en.wiktionary.org/wiki/atoom)

Ports, drivers, blocks and kits shared by the products in [Built on atoom](#built-on-atoom).

- **Ports** are abstract interfaces. A port is a Protobuf contract, its ConnectRPC stubs (Go, Rust), its documentation and a conformance kit.
- **Drivers** are implementations of one port. A driver is a library (the ConnectRPC handler and its logic) plus a thin main that serves it on a socket; the AWS drivers are served by one program, [`atoom-aws`](programs/aws/README.md). A release carries each driver in every form it can run in: library, tarball, `.deb` and `.rpm` package, OCI image and, where Lambda can run it, an extension zip.
- **Blocks** are contracts built from other ports and blocks. A block has no backend code, declares its dependencies and gets them passed in, has no cycles, and takes its rules from its host. There is one implementation per block, in the language of its main host. A block moves into atoom at its second consumer. The blocks are `seal`, `token`, `state` and `export`; [`seal`](blocks/seal/README.md), [`token`](blocks/token/README.md) and [`state`](blocks/state/README.md) are built, and `export` is designed. [quota](https://github.com/truvity/quota) is a project of its own, `truvity/quota`, and stays one; it is built over atoom's store port, and url-shortener is its first consumer.
- **Kits** are the tests every driver of a port, and every block, must pass. A kit runs through the ConnectRPC endpoint, in any language.

A consumer calls a port or a block through its generated client, always, also when the driver runs in the same process. The one exception is Cedar, which is used as a library; atoom's [policy](policy/README.md) loads the policy bundle. Anyone can write a driver, inside or outside this repository, and prove it with the port's kit. Each library has its own thin dependencies and its own documentation, and the whole repository has one version.

## What atoom is not

atoom owns the contracts and the implementations of the parts. It does not own a product:

- **sluis** (identity) keeps its actors, its registry, its grants and its release train. In v2, built on atoom, its store actor hosts the `state` block, and its key actor is to host `seal`.
- **session** (browser sessions) keeps its session contract, and builds its core as a block inside session first.
- **audit** keeps its model, its records, its classes and its operations. atoom's blob, transport and index ports serve it, and name none of it: the host declares what it needs ([record 0025](docs/decisions/0025-generic-blob-transport-and-index.md)).
- **ritueel** keeps its ceremonies and its OpenPGP keyring.

What atoom proves, and what each consumer proves, is [record 0014](docs/decisions/0014-what-atoom-proves.md).

## Built on atoom

Each product keeps its own repository and pins the atoom version it uses. What each product uses was checked against its `go.mod` and `Cargo.toml` files on 2026-12-18 (session on 2026-12-24); the version it pins is in those files and moves with its own releases.

| Product | What it uses from atoom | Status |
| --- | --- | --- |
| [session](https://github.com/truvity/session) | The `seal` and `token` blocks, the key, store, source and transport ports with their drivers, [policy](policy/README.md) and [socket](socket/README.md). It runs a `seal` block, mints tokens and hardens its process. | In use. |
| [audit](https://github.com/truvity/audit) | The `seal` block, with its key and store drivers, in its seal service; blob, store and transport drivers in its writer; the source driver in its config reader; the transport port in its emitter. | In use, in Go and in Rust. |
| [quota](https://github.com/truvity/quota) | The store port, [common](common/README.md), [socket](socket/README.md) and the transport port. quota is a project of its own, `truvity/quota`, and stays one; it is built over atoom's store port. | In use. |
| [url-shortener](https://github.com/truvity/url-shortener) | quota, and from atoom the store port with its postgres driver, the transport port with its NATS driver, [common](common/README.md) and [socket](socket/README.md). It is quota's first consumer. | In use. |
| [ritueel](https://github.com/opwerm/ritueel) | The key port and its [software](key/software/README.md) driver, in process, for the keys of a test root. | In use. |
| [sluis](https://github.com/opwerm/sluis) | v1 does not use atoom. v2 uses the store, key, source, blob, transport, index and destination ports with drivers, and its store actor hosts the `state` block. | In development. |

## Status

The current version is the latest tag on the [releases page](https://github.com/opwerm/atoom/releases); the [changelog](CHANGELOG.md) says what each release holds and what is on `master` since. Seventeen ports with kits and their drivers are built, one version for the whole repository:

| Port | What it abstracts | Drivers built |
| --- | --- | --- |
| [key](key/README.md) | private keys: sign, agree, attest | [software](key/software/README.md), [yubikeypiv](key/yubikeypiv/README.md), [awskms](key/awskms/README.md), [openbao](key/openbao/README.md), [service](key/service/README.md) (the root layer over a service of the `seal` contract, [record 0083](docs/decisions/0083-the-root-of-an-installation-without-a-cloud-key-service.md)), [yubikey](key/yubikey/README.md) (a library, first slice) |
| [store](store/README.md) | items with versions, expiry, indexes and a change log | [rqlite](store/rqlite/README.md), [memory](store/memory/README.md), [dynamodb](store/dynamodb/README.md), [postgres](store/postgres/README.md) |
| [source](source/README.md) | named values and their bytes | [file](source/file/README.md), [credential](source/credential/README.md), [appconfig](source/appconfig/README.md), [ssm](source/ssm/README.md) |
| [blob](blob/README.md) | write-once objects and conditional pointers | [fs](blob/fs/README.md), [fsreadonly](blob/fsreadonly/README.md), [s3](blob/s3/README.md); beside the drivers, the [receiver](blob/receiver/README.md) that lets other machines only add and the library [copies](blob/copies/README.md) ([record 0089](docs/decisions/0089-a-log-of-files-that-never-change-is-copied-in-order.md)) |
| [largefile](largefile/README.md) | large files written once, put and read as streams ([record 0093](docs/decisions/0093-large-files-are-a-port-of-their-own.md); step 1 and part of steps 2 and 3) | [fs](largefile/fs/README.md), [s3](largefile/s3/README.md); beside them the libraries [keep](largefile/keep/README.md) and [postgres](largefile/postgres/README.md) |
| [transport](transport/README.md) | a durable ordered queue | [spool](transport/spool/README.md), [nats](transport/nats/README.md), [sqs](transport/sqs/README.md) |
| [index](index/README.md) | a search index of an append-only log | [sqlite](index/sqlite/README.md) |
| [search](search/README.md) | documents that change, found by their words and fields | [sqlite](search/sqlite/README.md), [postgres](search/postgres/README.md) ([record 0067](docs/decisions/0067-search-is-a-port-of-its-own-beside-index.md)) |
| [destination](destination/README.md) | where a published document goes | [dir](destination/dir/README.md) |
| [convert](convert/README.md) | a document in, its text out by page ([record 0068](docs/decisions/0068-convert-is-a-port.md)) | [pdf](convert/pdf/README.md), [office](convert/office/README.md), [scan-openai](convert/scan-openai/README.md), [scan-blocks](convert/scan-blocks/README.md) |
| [transcribe](transcribe/README.md) | a recording in, what is said out by time and language ([record 0074](docs/decisions/0074-voice-is-a-port-of-its-own.md)) | [openai](transcribe/openai/README.md) |
| [describe](describe/README.md) | a picture in, a description for search out ([record 0071](docs/decisions/0071-ai-is-a-port-for-each-task.md)) | [openai](describe/openai/README.md) |
| [embed](embed/README.md) | texts in, a vector for each out, for a search by meaning ([record 0078](docs/decisions/0078-embed-and-rerank-are-two-ports.md)) | [openai](embed/openai/README.md) |
| [rerank](rerank/README.md) | a question and candidate texts in, a score for each out, to order the hits of a search ([record 0078](docs/decisions/0078-embed-and-rerank-are-two-ports.md)) | [openai](rerank/openai/README.md) |
| [notify](notify/README.md) | a short notice of a configured sentence, send only ([record 0073](docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md)) | [mail](notify/mail/README.md), [telegram](notify/telegram/README.md) |
| [ask](ask/README.md) | a question with fixed answers and one answer | [telegram](ask/telegram/README.md) |
| [directory](directory/README.md) | a company directory, read only | [google](directory/google/README.md), [entra](directory/entra/README.md), [memory](directory/memory/README.md) ([record 0062](docs/decisions/0062-the-directory-is-a-connectrpc-port.md)) |

Three blocks are built: [seal](blocks/seal/README.md), data keys per purpose and scope, sealing, keyed hashes and signing by purpose, over the key and store ports; [token](blocks/token/README.md), compact JWS signed by purpose through `seal`, with a rotation ring of keys kept in the store; and [state](blocks/state/README.md), in Rust, a registry of kinds that each product declares over the store and source ports (items, config and secrets, counters, with a thin main `block-state`). The block `export` is designed ([record 0035](docs/decisions/0035-the-export-block.md)) and is built when a second consumer is named. What [the security repairs of 0.38.0 to 0.42.0](docs/security-0.38-0.42.md) changed in `seal` and `token`, and what to do, is on one page.

The Cedar loader is [policy](policy/README.md): the policy bundle, its loading rules and the decision test set, in Go and Rust ([record 0019](docs/decisions/0019-the-policy-bundle-and-its-loader.md)). No configuration is signed ([record 0052](docs/decisions/0052-configuration-is-never-signed-and-the-signed-mode-is-removed.md)): the loader and the state block read the plain document their source serves, trusted by who may write that source.

The shared libraries are [common](common/README.md) (the types every port speaks), [model](model/README.md) (what the drivers of AI tasks share when they ask a model, [record 0071](docs/decisions/0071-ai-is-a-port-for-each-task.md)), [sentence](sentence/README.md) (the configured sentences of `notify` and `ask`), [socket](socket/README.md) (the socket host and its guard), [telegram](telegram/README.md) and [telegram/bot](telegram/bot/README.md) (the Telegram core and the Bot API client of the bot drivers), [strictjson](strictjson/README.md) (the strict JSON reader of a config document, which `policy` and the state block share), [store/export](store/export/README.md) (the digest and the check of an `Export` of the store port), [key/sealed](key/sealed/README.md) (a program opens its sealed keys once, at its start, [record 0092](docs/decisions/0092-a-program-opens-its-sealed-keys-once-at-its-start.md)) and, for the card driver, [key/slotplan](key/slotplan/README.md), [key/pinrelease](key/pinrelease/README.md) and, for a card over direct USB, [key/usbccid](key/usbccid/README.md) (discovery, the claimed interface and, in its package `ccid`, the CCID reader; [record 0026](docs/decisions/0026-one-yubikey-driver-over-direct-usb.md)) and [key/pivattest](key/pivattest/README.md) (the check of a YubiKey PIV attestation, with no card and no cgo). For the passkey side of a key there is [key/usbhid](key/usbhid/README.md) (it asks which key a person touches and reads the serial; it changes nothing on a key).

A Go or a Rust program connects the official OpenTelemetry libraries with [otel](otel/README.md); nothing leaves the machine unless an address is set.

A Go host binds drivers by name through the registry [driver](driver/README.md): it adds the entries of the drivers it links and one socket entry, and each binding is checked against the driver's `Capabilities` at start ([record 0037](docs/decisions/0037-driver-selection-and-registration.md)).

Planned: the block `export`, the rest of the block `state`, the rest of the YubiKey driver (its card contract and a thin main) and more drivers (rqlite and PostgreSQL indexes). The Lambda extension zips are released since 0.15.0; one ran on real Lambda on 2026-12-25, in front of a table and a bucket ([tried on real AWS](programs/aws/README.md#tried-on-real-aws)). A program that opens keys runs on Lambda only with a setting, because Lambda leaves its memory readable to the other processes of the function ([record 0085](docs/decisions/0085-one-program-for-every-installation-shape.md)). The order is the [plan](docs/plan.md).

## Documents

- [Documentation index](docs/README.md): every document, the port, block and driver pages included.
- [Architecture](docs/architecture.md): the layout of the repository, the kinds of thing in it and the dependency rules.
- [Decision records](docs/decisions/README.md): what was decided and why.
- [The plan](docs/plan.md): what is built, and the steps that come next; [session as a consumer](docs/plan.md#session-as-a-consumer) lists what truvity/session asks of atoom.
- [The call context](docs/call-context.md): the deadline and the correlation id that every client of a port sends and every thin main hands down.
- [The socket guard](docs/socket-guard.md): how every thin main guards its UNIX socket.
- [Packages, images and tarballs](docs/packages.md): every driver in every form it is released in, Lambda included.
- [Installation shapes](docs/installation-shapes.md): what is tested on one machine, on three boards, in containers and on Lambda, and what is not.
- [Releasing](docs/release.md): how a release is made, step by step.
- [Upgrading](docs/upgrading.md): what each release asks of you when you move to it.
- [Provenance](docs/provenance.md): where the code and the documents came from.
- [Archive](docs/archive/README.md): the extraction plan, as history.

Each port has a page, `<port>/docs/<port>-port.md`, linked from its README and from [architecture](docs/architecture.md#ports), and each block a page, `blocks/<name>/docs/<name>-block.md`.

## Development

The environment is [devbox](https://www.jetify.com/devbox) (`devbox shell`, or direnv through `.envrc`); every command below is a [Justfile](Justfile) recipe, run as `devbox run -- just <recipe>`.

| Recipe | What it does |
| --- | --- |
| `just check` | everything CI runs |
| `just go-card` | the card driver built, vetted, linted and tested with its build tag `atoom_card` (cgo, libpcsclite or the PC/SC framework) |
| `just build`, `just test` | every Go module (from `go.work`) and the Cargo workspace |
| `just lint` | golangci-lint, rustfmt and Clippy, `buf lint`, shellcheck, actionlint |
| `just conformance` | build each conformance kit once and run it against every driver built on this machine, through the driver's socket |
| `just gen`, `just gen-check` | generate the code of every port from its proto files; fail when it is not current |
| `just check-isolation` | the dependency rules: no driver requires another driver, a port requires only the runtimes, a library around an engine requires no driver or block, no program imports test support |
| `just check-versions` | every pinned runtime agrees with [versions.yaml](versions.yaml) |
| `just release-prepare X.Y.Z`, `just release-rehearsal` | `just release-prepare X.Y.Z` opens the release PR; after it merges, the release bot tags ([record 0045](docs/decisions/0045-release-tags-are-cut-by-the-release-bot.md)). `just release-tag X.Y.Z --dry-run` and `just release-tag X.Y.Z` are break-glass only. See [docs/release.md](docs/release.md) |
| `just release-packages`, `just release-smoke`, `just release-images-rehearsal` | build every driver's tarball, packages and image on this machine (docker needed), install and run them in containers, push the images to a throw-away registry; see [docs/packages.md](docs/packages.md) |
| `just release-check-table`, `just release-candidate-test` | the table of the drivers against the tree; the candidate scripts on fixtures |

CI runs on GitHub-hosted runners for linux/amd64, linux/arm64 and macOS (arm64); the one required check is `check`. On each of the three, the Go modules (in four parts, `just go-test keys`, `pdf`, `search` and `rest`; `just check-go-parts` holds that no module falls out), the Cargo workspace and the conformance kits run as jobs side by side. Their Go and Cargo caches are saved by runs of a push to `master` alone; pull requests only restore them, and nothing that builds a candidate or a release does.

Code of a pull request runs on GitHub-hosted runners only. A self-hosted runner (a board with a card, a machine on a private network) runs
the code it is given, and a fork's pull request is code anyone can write, so a self-hosted runner is used only in a workflow of its own that
nothing but a push to `master`, a tag, a schedule or `workflow_dispatch` starts.

`just check-runners` (part of `just lint`) keeps a workflow that would hand code of a pull request to a self-hosted runner from being
merged. A workflow is trusted only when every trigger it has is `push`, `schedule` or `workflow_dispatch` (or `workflow_call` from trusted
workflows only); every other workflow, and every workflow it calls through `uses: ./.github/workflows/...`, must name in `runs-on` only
labels of the exact list of GitHub-hosted runners, directly or through a matrix value, must not say `self-hosted`, and must call no
reusable workflow of another repository. The check reads the YAML line by line and fails closed: what it cannot read (flow style, quoted
keys, anchors, a runner group, an expression, a matrix made by an expression) is refused.

The check cannot stop the run of a fork's pull request from asking for a self-hosted runner: that run uses the workflow files of the pull
request, not those of `master`. The runner side has to hold that line: a self-hosted runner sits in a runner group that only selected
workflows, pinned to `master`, may use; the group is not open to public repositories; and workflows of pull requests from forks need an
approval before they run. A workflow that a push to `master` starts runs whatever `master` holds, the dependency updates that merge
themselves included, so a self-hosted runner trusts every change that can reach `master`.

`.github/workflows/hardware.yaml` is that workflow of its own: the `key/yubikey` and `programs/unseal` tests against a real card that need no person, on an
external arm64 test board, started by hand from `master` with `gh workflow run hardware.yaml -f runner=<label> -f serial=<serial>`.
`runner` is the one-time label of the board's runner and `serial` the serial number of its test card, which must be in the state that
[the driver's page](key/yubikey/README.md#tests) says. The binary is built on a hosted runner; the board only runs it.

## Licence

MIT. See [LICENSE](LICENSE).
