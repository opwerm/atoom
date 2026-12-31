# Packages, images and tarballs

Every driver of atoom is released three ways, under the one version of the repository ([decision 0005](decisions/0005-one-version-for-the-repository.md), [0007](decisions/0007-release-management.md)): as a **tarball**, as a **`.deb` and an `.rpm` package**, and as an **OCI image**; and the drivers of the Lambda column below also as a **Lambda extension zip**. The libraries (Go modules and Rust crates) are released as before and are what a consumer links in-process, on a Lambda function for one. The packages and the images are for a consumer that cannot embed a driver, or runs it as a process of its own: a systemd host, or a sidecar. Helm charts are not part of atoom (decision 0007): a chart references the images by digest.

The table of what is released is [`tools/release/drivers.tsv`](../tools/release/drivers.tsv), one row for each executable; every script reads it, and `just release-check-table` fails when a thin main of the tree is neither a row nor one of the programs that are not released (the conformance kits, the bench of the card driver).

| Driver | Executable (`/usr/bin`) | Package | Image `ghcr.io/opwerm/…` | Tarballs | Lambda extension zip |
| --- | --- | --- | --- | --- | --- |
| `key/software` | `atoom-key-software` | `atoom-driver-key-software` | `atoom-key-software` | linux | no: its keys are long-lived and lie in files, and it does not start there ([0085](decisions/0085-one-program-for-every-installation-shape.md)) |
| `key/yubikeypiv` | `atoom-key-yubikeypiv` | `atoom-driver-key-yubikeypiv` | `atoom-key-yubikeypiv` | linux | no: Lambda has no hardware |
| `key/openbao` | `atoom-key-openbao` | `atoom-driver-key-openbao` | `atoom-key-openbao` | linux, darwin | extension zip; a root that decrypts or encrypts starts only with `--allow-memory-read-by-same-user` ([0085](decisions/0085-one-program-for-every-installation-shape.md)) |
| `key/service` | `atoom-key-service` | `atoom-driver-key-service` | `atoom-key-service` | linux | extension zip; a root that decrypts or encrypts starts only with `--allow-memory-read-by-same-user` ([0085](decisions/0085-one-program-for-every-installation-shape.md)) |
| `store/postgres` | `atoom-store-postgres` | `atoom-driver-store-postgres` | `atoom-store-postgres` | linux, darwin | no: a Lambda function reaches no PostgreSQL of a cluster, and a Go host links the library instead |
| `store/rqlite` | `atoom-store-rqlite` | `atoom-driver-store-rqlite` | `atoom-store-rqlite` | linux | no: Lambda runs no rqlite |
| `store/memory` | `atoom-store-memory` | `atoom-driver-store-memory` | `atoom-store-memory` | linux | no: each Lambda environment would hold a map of its own and lose it unnoticed ([0053](decisions/0053-a-block-moves-in-at-its-second-consumer-its-origin-adopts-it-and-an-unused-piece-leaves-the-release-table.md)); a Go function links the library instead |
| `source/file` | `atoom-source-file` | `atoom-driver-source-file` | `atoom-source-file` | linux | extension zip; a Go function links the Go [`source/file`](#the-go-file-driver) instead |
| `source/credential` | `atoom-source-credential` | `atoom-driver-source-credential` | `atoom-source-credential` | linux | no: Lambda has no systemd credentials |
| `blob/fs` | `atoom-blob-fs` | `atoom-driver-blob-fs` | `atoom-blob-fs` | linux | no: Lambda has no lasting local disk |
| `blob/fsreadonly` | `atoom-blob-fsreadonly` | `atoom-driver-blob-fsreadonly` | `atoom-blob-fsreadonly` | linux | no: Lambda has no lasting local disk |
| `blob/receiver` | `atoom-blob-receiver` | `atoom-driver-blob-receiver` | `atoom-blob-receiver` | linux | no: it listens for other machines and keeps their files on a local disk |
| `largefile/fs` | `atoom-largefile-fs` | `atoom-driver-largefile-fs` | `atoom-largefile-fs` | linux | no: Lambda has no lasting local disk |
| `transport/spool` | `atoom-transport-spool` | `atoom-driver-transport-spool` | `atoom-transport-spool` | linux | no: Lambda has no lasting local disk |
| `transport/nats` | `atoom-transport-nats` | `atoom-driver-transport-nats` | `atoom-transport-nats` | linux, darwin | extension zip, for a function in another language; a Go host links the library instead ([record 0023](decisions/0023-session-to-done-first.md)) |
| `index/sqlite` | `atoom-index-sqlite` | `atoom-driver-index-sqlite` | `atoom-index-sqlite` | linux | no: Lambda has no lasting local disk |
| `search/sqlite` | `atoom-search-sqlite` | `atoom-driver-search-sqlite` | `atoom-search-sqlite` | linux, darwin | no: Lambda has no lasting local disk |
| `search/postgres` | `atoom-search-postgres` | `atoom-driver-search-postgres` | `atoom-search-postgres` | linux, darwin | no: as `store/postgres` |
| `destination/dir` | `atoom-destination-dir` | `atoom-driver-destination-dir` | `atoom-destination-dir` | linux | no: Lambda has no lasting local disk |
| `convert/pdf` | `atoom-convert-pdf` | `atoom-driver-convert-pdf` | `atoom-convert-pdf` | linux | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open) |
| `convert/office` | `atoom-convert-office` | `atoom-driver-convert-office` | `atoom-convert-office` | linux | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open) |
| `convert/scan-blocks` | `atoom-convert-scan-blocks` | `atoom-driver-convert-scan-blocks` | `atoom-convert-scan-blocks` | linux, darwin | no extension zip yet: not tried; a Go function links the library instead |
| `convert/scan-openai` | `atoom-convert-scan-openai` | `atoom-driver-convert-scan-openai` | `atoom-convert-scan-openai` | linux, darwin | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open); a Go function links the library instead |
| `describe/openai` | `atoom-describe-openai` | `atoom-driver-describe-openai` | `atoom-describe-openai` | linux, darwin | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open); a Go function links the library instead |
| `embed/openai` | `atoom-embed-openai` | `atoom-driver-embed-openai` | `atoom-embed-openai` | linux, darwin | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open); a Go function links the library instead |
| `rerank/openai` | `atoom-rerank-openai` | `atoom-driver-rerank-openai` | `atoom-rerank-openai` | linux, darwin | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open); a Go function links the library instead |
| `transcribe/openai` | `atoom-transcribe-openai` | `atoom-driver-transcribe-openai` | `atoom-transcribe-openai` | linux, darwin | extension zip, with [a setting](#a-program-whose-memory-lambda-leaves-open); a Go function links the library instead |
| `notify/mail` | `atoom-notify-mail` | `atoom-driver-notify-mail` | `atoom-notify-mail` | linux, darwin | extension zip, untested; the heartbeat and the expected templates do not work there |
| `notify/telegram` | `atoom-notify-telegram` | `atoom-driver-notify-telegram` | `atoom-notify-telegram` | linux, darwin | extension zip, untested; as `notify/mail` |
| `ask/telegram` | `atoom-ask-telegram` | `atoom-driver-ask-telegram` | `atoom-ask-telegram` | linux, darwin | no: it polls and holds state |
| `blocks/token` (a block) | `atoom-block-token` | `atoom-block-token` | `atoom-block-token` | linux, darwin | no: a Go function links the block instead |
| `blocks/state` (a block) | `atoom-block-state` | `atoom-block-state` | `atoom-block-state` | linux | no: a Rust host links the crate, and a Lambda function reaches its state through a host of its own |
| [`programs/aws`](../programs/aws/README.md) (a program: `key/awskms`, `store/dynamodb`, `source/appconfig`, `source/ssm`, `blob/s3`, `largefile/s3`, `transport/sqs`) | `atoom-aws` | `atoom-aws` | `atoom-aws` | linux, darwin | extension zip, for a function in another language; a Go function links the libraries instead ([record 0023](decisions/0023-session-to-done-first.md)) |
| [`programs/unseal`](../programs/unseal/README.md) (a program that a person starts) | `atoom-unseal` | `atoom-unseal` | `atoom-unseal` | linux | no: it asks a person |

**Programs** are the third kind of row ([record 0072](decisions/0072-the-aws-drivers-are-one-program.md)): one executable over several drivers, with a configuration file that says which instances run. `atoom-unseal` is a command and no driver: it has no unit, no settings and no maintainer scripts, and its package makes no link for age. The AWS drivers have no executable of their own.

**Blocks** are the second kind of row. The thin main of a block is how a host in another language reaches it (sluis's Rust `signer` reaches the `token` block, [record 0020](decisions/0020-the-token-block-is-stateless.md); a Go host such as audit reaches the Rust `state` block, [record 0028](decisions/0028-the-state-block-and-its-registry-of-kinds.md)), and it is released in the same forms as a driver, under names of its own: `atoom-block-<name>` for the executable, the package, the tarball and the image. The release scripts treat the two kinds alike, and the checks hold each to its names: `release-check-table`, the packages, the smoke, and the evidence of the candidate, which lists the blocks it smoked beside the drivers.

The **Lambda** column is the form of [record 0010](decisions/0010-distribution-per-driver-and-lambda.md), shaped by [record 0038](decisions/0038-how-a-driver-runs-as-a-lambda-extension.md) (the shape `lambda-extension`): for each driver that says "extension zip", one zip for **arm64** (Lambda functions are arm64 only), `atoom-<id>_<version>_linux_arm64.zip`, that holds one file, `extensions/atoom-<id>`: the executable of the linux/arm64 tarball, byte for byte. The `lambda` column of [`drivers.tsv`](../tools/release/drivers.tsv) says which rows have one. A Go driver used by a Go function needs no extension: the function links the library and mounts its handler in-process ([0023](decisions/0023-session-to-done-first.md)). **On real Lambda only the `atoom-aws` zip was tried** (2026-12-25); the others are untested. Every one but `transport/nats` is started in CI the way Lambda does it, beside a stand-in of its API (`tools/scripts/conformance-lambda.sh`).

Planned drivers, each released in every form it can run in once it is built:

| Driver | Backend | Lambda | Step |
| --- | --- | --- | --- |
| `index/rqlite`, `index/postgres` | rqlite; PostgreSQL with row-level security | `index/postgres`: extension zip | B15 |

## The Lambda extension

The thin main is the extension ([record 0038](decisions/0038-how-a-driver-runs-as-a-lambda-extension.md)). Lambda starts `/opt/extensions/atoom-<id>` with no argument, and the program sees from the variables that Lambda reserves that it is an extension and no function ([record 0085](decisions/0085-one-program-for-every-installation-shape.md)). Then it:

- serves with the flags of the environment variable **`ATOOM_<ID>_ARGS`**, a JSON array of strings (the id in capitals, dashes as underscores: `ATOOM_KEY_AWSKMS_ARGS`), the flags of `serve` for a main that has that subcommand;
- serves on **`/tmp/atoom/<id>.sock`** unless the array names `--socket`; the guard's default (the uid of the process) admits the function, which Lambda runs as the same user;
- registers with the Extensions API for `SHUTDOWN` once its socket answers, so the function's runtime starts after the driver is ready, and stops on `SHUTDOWN` as on SIGTERM.

`atoom-aws` differs in two points: `ATOOM_AWS_ARGS` is the flags of `serve`, normally `["--config","/var/task/atoom-aws.json"]`, no `--socket` is added (the file names the sockets, under `/tmp`), and it registers once every listener is bound ([an example](../programs/aws/README.md#as-a-lambda-extension)).

### A program whose memory Lambda leaves open

Lambda does not let a process close its memory to the other processes of its user ([record 0085](decisions/0085-one-program-for-every-installation-shape.md)). So these programs stop there with an error, unless their flags hold **`--allow-memory-read-by-same-user`**: `atoom-aws` with a key that decrypts, encrypts under a root or agrees, and the drivers that work on files, pictures, speech and texts, `convert/pdf`, `convert/office`, `convert/scan-openai`, `describe/openai`, `embed/openai`, `rerank/openai` and `transcribe/openai`.

- With the flag, every other process of the same function can read what the program holds: the opened keys, or the files, and a token for the model server. That is the function itself and every extension, whoever wrote it. The start line says `MISSING dumpable`.
- In every other place the flag changes nothing.
- `convert/pdf` starts a process for each file, and that process reads a file from a stranger. On Lambda it cannot close itself to the driver, nor the driver to it, and Lambda gives neither Landlock nor seccomp (seen on real Lambda, 2026-12-27). What still holds it is its limits and WebAssembly. So it needs `--allow-unconfined` there too ([its page](../convert/pdf/README.md#a-host-that-lacks-a-part)).
- `convert/office` starts a process for each file too, and needs `--allow-unconfined` there for the same reason. Its process has its limits alone: there is no WebAssembly around it. It was **not tried on real Lambda**.
- `convert/pdf` compiles PDFium at each start. On real Lambda (arm64, 2026-12-27) that took about 4.2 seconds, with 512 MB of memory as with 2048 MB, and Lambda gives an extension 10 seconds. It used 380 MB.
- The picture, embedding, re-ranking and speech drivers were **not tried on real Lambda**; CI starts them beside a stand-in that refuses the same.

Started with arguments, or in any other place, the same executable runs as it always did. A function that needs a driver in another language sets the variable, for example `ATOOM_SOURCE_FILE_ARGS=["--dir","/opt/<project>/config"]`, and dials the socket. Merging the zips a function needs into **one layer** is the consumer's: each zip holds one file under `extensions/`, so unpacking them into one tree and zipping it makes the layer. atoom ships no layer tool.

## The Go file driver

`source/file` is a driver in two languages, in one directory ([its page](../source/file/README.md)). The Rust crate is the row `source-file` above: the executable `atoom-source-file`, the package, the image, the tarball. The Go module `atoom.id/source/file` is **a library**: it is what a Go function or a Go host links in, with no Lambda zip ([0010](decisions/0010-distribution-per-driver-and-lambda.md)). Its thin main (`cmd/file`) serves the conformance run, and a Go host that wants a sidecar builds it; it has no row because the id of a row is its directory (`source-file`), a release carries one executable for one driver, and the Rust one holds the name. The Go library is released as every Go module is: a tag `source/file/vX.Y.Z` with the tag of the repository.

`store/memory` is the same: the released program is the Rust one, and the Go module `atoom.id/store/memory` is a library ([its page](../store/memory/README.md)).

## The naming rules

One name for each driver, the **id**, `<port>-<driver>`: the directory of the driver with its slash turned into a dash (`store/rqlite` is `store-rqlite`). A block's id is `block-<name>` for its directory `blocks/<name>` (`blocks/token` is `block-token`), and a program's is `<name>` for `programs/<name>` (no dash). Everything else is the id with a fixed prefix:

| Thing | Name | Why |
| --- | --- | --- |
| The executable, in the tarball, the package and the image | `atoom-<id>`, at `/usr/bin/atoom-<id>` | The thin mains are called `software`, `awskms`, `dynamodb`, `yubikeypiv` in Go and `store-rqlite`, `source-file` in Rust: two rules in one directory. The `atoom-` prefix keeps a driver off the name of anything else in `/usr/bin`, and the port is in the name because a driver name alone (`memory`, `file`, `dir`) says nothing. The program's own help and `--version` still print the name of the thin main. |
| The package | `atoom-driver-<id>` for a driver; `atoom-<id>` for a block (`atoom-block-<name>`) and for a program (`atoom-aws`) | A package of a driver, as sluis names its own (`sluis-driver-<owner>-<name>`), so that a sluis package can depend on it. A block is not a driver, and its package says so; its id already starts with `block-`. |
| The image | `ghcr.io/opwerm/atoom-<id>:<version>` (releases made before the [move](decisions/0063-the-repository-moves-to-opwerm.md) are under `ghcr.io/truvity/`) | One image for each driver. The tag is the version, `0.2.0`: there is no `latest` and no floating tag, and a tag is never moved. A consumer pins the digest, which `release-images.txt` lists. |
| The tarball | `atoom-<id>_<version>_<os>_<arch>.tar.gz` | Holds `atoom-<id>`, `LICENSE` and `README.md`, at the top. |
| The Lambda extension zip | `atoom-<id>_<version>_linux_arm64.zip` | The group's name of a Lambda asset, `<project>-<component>_<version>_linux_<arch>.zip`: the tarball's name with `.zip`, so the two never take one name. Holds `extensions/atoom-<id>` alone, mode 0755; Lambda's name of the extension is its file name. |

The packages come out as `atoom-driver-<id>_<version>-1_<amd64|arm64>.deb` and `atoom-driver-<id>-<version>-1.<x86_64|aarch64>.rpm`, and a block's as `atoom-block-<name>_<version>-1_<arch>.deb` and `atoom-block-<name>-<version>-1.<arch>.rpm`.

## What runs where

- **Architectures.** linux/amd64 and linux/arm64 for every driver, packages and images alike (the images are multi-architecture manifests); the Lambda zips for arm64 only. **darwin/amd64 and darwin/arm64 tarballs** only for the Go programs that are pure Go and can run there: `atoom-aws`, `store/postgres`, `search/sqlite`, `search/postgres`, `transport/nats`, and the thin main of `blocks/token`. The Rust drivers are Linux only or have no consumer on macOS; the card driver is not built for macOS (its PC/SC build there is unverified, [record 0004](decisions/0004-multi-architecture.md)); `key/software` is not either, because its thin main hardens every command but `version` ([record 0049](decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)) and the hardening is Linux only. The macOS tarball of `atoom-aws` serves KMS signing keys only; a declaration with a `ROOT` purpose that decrypts or encrypts, or a purpose that agrees (a seal block's wrapping key always does), hardens the process and does not start there ([record 0055](decisions/0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)). Likewise the macOS tarball of `blocks/token` serves only a server over `--seal-socket`: its minter (`--role minter`) and its server with a hosted seal block (`--key-socket`) harden the process and refuse to start on macOS.
- **Static executables.** Go with CGO off, Rust through cargo-zigbuild to static musl: no C library is needed at run time, and one executable runs on any Linux. The one exception is the card driver.
- **The card driver, `key/yubikeypiv`,** links libpcsclite with cgo. It is never cross-compiled: it is built on a runner of each architecture, in an Ubuntu 22.04 userland whose glibc (2.35) is older than every system the packages support, and the build fails if the executable asks for a symbol newer than `GLIBC_2.34`, the glibc of Amazon Linux 2023. Its package depends on **`pcscd`** and **`libpcsclite1`** (`pcsc-lite` and `pcsc-lite-libs` on Rocky and Amazon Linux) and recommends the CCID driver (`libccid`, `pcsc-lite-ccid`). No other package has a dependency.

## The packages

- The executable in `/usr/bin`, the README of the driver and [the socket guard](socket-guard.md) in `/usr/share/doc/<package>/`, the licence in `copyright` (deb) or `/usr/share/licenses/<package>/` (rpm). A driver whose directory has a `THIRD_PARTY_NOTICES` file (an executable that holds other people's programs, such as `convert/pdf`) also has it in `/usr/share/doc/<package>/` and in its tarball. Nothing else.
- **No systemd unit, no user, no directory of state, no configuration, no maintainer script**, in the package of a driver or a block ([`atoom-aws`](#the-package-of-atoom-aws) is the exception). How a driver is run, as which user, with which callers and where its state lives, is the deployment's, and so the consumer's. A package that created a user or a unit would take that decision from the consumer, and two consumers want different ones. The flags are in each driver's README and in [the socket guard](socket-guard.md); the checks of the release refuse such a package that holds a file outside `/usr/bin` and `/usr/share/{doc,licenses}` or has a script. [Record 0072](decisions/0072-the-aws-drivers-are-one-program.md) makes `atoom-aws` the one exception, and the check (`tools/release/check-package.sh`) allows it exactly its template unit, its empty settings directory and its three maintainer scripts.
- A unit of a consumer starts it like this (the card driver adds `--admin-socket`, see its README):

  ```text
  ExecStart=/usr/bin/atoom-store-rqlite --socket /run/example/store.sock --allow-uid 1001 ...
  ```

  `--socket PATH` is the one flag that every driver has; `--allow-uid`, `--allow-any-uid`, `--socket-gid` and `--socket-mode` guard it. The default is mode 0600 and the uid of the process.
- Built with [nfpm](https://nfpm.goreleaser.com/) from the same executables as the tarballs, with the time of the commit as the time of every file, so that nothing in a file depends on when it was built. (No claim of bit-for-bit reproducibility: it is not measured, as in sluis.)

## The package of atoom-aws

`atoom-aws` ships what a driver's package does not ([record 0072](decisions/0072-the-aws-drivers-are-one-program.md)):

| What | Where |
| --- | --- |
| The template unit, **installed disabled** | `/usr/lib/systemd/system/atoom-aws@.service`: the instance `NAME` reads `/etc/atoom/aws/NAME.json`, and is skipped (not failed) without it |
| The settings directory, **empty** | `/etc/atoom/aws/` |
| Examples | `/usr/share/doc/atoom-aws/examples/` (`keys.json`, `data.json`, `purposes.json`); a minimised system that leaves out `/usr/share/doc` has none |
| Maintainer scripts | `daemon-reload`; an update restarts the instances that run; a removal stops them; settings files stay |

The package enables and starts nothing and ships no preset. The unit, the login to AWS and the callers of a socket are on the program's page: [on your own server](../programs/aws/README.md#on-your-own-server).

### With Ansible

An example, not a role: install, write the settings, enable the instance and wait for it. `check` calls nothing and takes any path, so it serves as `validate:` (the name of an instance, at most 21 lower-case letters, digits and `-`, it judges only for a file in `/etc/atoom/aws/`); a file that the settings name (a key instance's `purposes`) must be on the host first.

```yaml
- hosts: app
  become: true
  tasks:
    - name: Install atoom-aws
      ansible.builtin.package:
        name: atoom-aws
        state: present

    - name: Write the settings of the instance data
      ansible.builtin.template:
        src: atoom-aws-data.json.j2
        dest: /etc/atoom/aws/data.json
        mode: "0644"
        validate: /usr/bin/atoom-aws check --config %s
      notify: Restart atoom-aws data

    - name: Enable and start the instance
      ansible.builtin.systemd_service:
        name: atoom-aws@data.service
        enabled: true
        state: started
        daemon_reload: true

    - name: Apply a change of the settings now
      ansible.builtin.meta: flush_handlers

    - name: Wait until every listener answers
      ansible.builtin.command: /usr/bin/atoom-aws ready --config /etc/atoom/aws/data.json
      register: ready
      until: ready.rc == 0
      retries: 30
      delay: 2
      changed_when: false

  handlers:
    - name: Restart atoom-aws data
      ansible.builtin.systemd_service:
        name: atoom-aws@data.service
        state: restarted
```

The package comes from the release's files (a repository of your own, or `ansible.builtin.apt` with `deb:` and `ansible.builtin.dnf` with the `.rpm`'s path). A file written again with the same content changes nothing, so nothing restarts.

## The images

- **Base:** `gcr.io/distroless/static-debian12:nonroot`, pinned by digest, for the static drivers; `gcr.io/distroless/base-debian12:nonroot` and the one library `libpcsclite1` from Debian 12 for the card driver (taken in a stage that runs on the build platform, so nothing runs under emulation, at the version pinned in `deploy/release/Dockerfile.native.tmpl`, so that the tag run takes the version the candidate smoked). No shell and no package manager.
- **Non-root:** uid and gid 65532. The socket path and every other setting are **flags**: the image has an entrypoint (the executable) and no default command, so `docker run IMAGE --socket /run/atoom/s.sock` is the whole command. A sidecar and its caller share a volume for the socket; the socket admits the uid of the process (65532) unless `--allow-uid UID` (the caller's) or `--socket-gid GID` says otherwise.
- **The card driver in a container** reaches the `pcscd` of its host through the socket `/run/pcscd/pcscd.comm`, which the consumer mounts; the card service is not in the image.
- **Labels:** `org.opencontainers.image.{title,description,version,revision,source,url,documentation,licenses,vendor,base.name}`. `revision` is the commit; the release keeps a tag that a run of the same release already pushed from the same commit and refuses one pushed from another. The label is only the word of whoever pushed the image, so a kept image must also be an index of exactly the release's platforms, each with the config the release builds (entrypoint, user, no command, the environment and working directory of the pinned base) and the executable of this release's tarball byte for byte (`tools/release/images.sh` reads the index by digest, pulls each platform's image by digest and compares `/usr/bin/<name>`); otherwise the tag is refused. The other layers of a kept image (the base, the libraries) are not proven.
- **Multi-architecture:** one manifest with linux/amd64 and linux/arm64, and a BuildKit **provenance attestation** (mode max) in the index.
- The executable in an image is the executable of the tarball, byte for byte: the tag run adds it to a base image and builds nothing.

## The Lambda zips

- Made by `tools/lambdazip` from the executables of the tarballs: one deflated entry, `extensions/atoom-<id>`, mode 0755 made on Unix, the time of the commit, no directory entry, no comment. The same executable and time give the same bytes: `package.sh` makes every zip twice, the second time in another time zone, and fails unless they match.
- `check-dist.sh` holds each to its row and to the layout Lambda expects (`tools/release/check-lambda-zip.sh`: the one entry, its mode, the executable of the linux/arm64 tarball byte for byte), and `release-check-table` refuses the `lambda` column on a native build (the card driver) or a block.

## Checks and provenance

- `SHA256SUMS` over every file of the release, and a `.sha256` beside every tarball, package and Lambda zip (`sha256sum --check`).
- An **SPDX SBOM** beside every tarball and Lambda zip (syft; the Go modules from the build information of the executable, the Rust crates from the list `cargo auditable` records in it) and one for every image, made from the registry after the push.
- A **GitHub artifact attestation** (keyless, Sigstore) of the digests in `SHA256SUMS`, made by the release workflow after it held every file to the evidence of the candidate: `gh attestation verify FILE --repo opwerm/atoom` (`--repo truvity/atoom` for a release made before the [move](decisions/0063-the-repository-moves-to-opwerm.md)). It attests that these digests were published by that workflow run on that tag; the candidate run that built them is named in the evidence.
- `release-images.txt`: the reference with the digest of every image.
- Nothing is signed beyond that, as in sluis: the tags are annotated and unsigned, cut by the release bot ([record 0045](decisions/0045-release-tags-are-cut-by-the-release-bot.md); an owner's break-glass tags are signed), and signing of artifacts waits.

## Building it

[`docs/release.md`](release.md) has the flow. In short: `candidate.yaml` builds everything once on both architectures, assembles the files (the Lambda zips with them), installs every package on Ubuntu 24.04, Rocky Linux 10 and Amazon Linux 2023 and runs every executable and image (`--version`; for `atoom-aws` also that nothing is enabled or running, that `check` takes the examples and that settings outlive the removal), writes the evidence, and shows that its gate refuses a changed byte, an extra file, a missing file, another commit, a rehearsal's evidence and an incomplete smoke. The tag run takes those bytes and publishes them.

On one machine (it needs docker, for the card driver and the smoke):

```text
just release-packages [VERSION] [ARCH]   # executables, tarballs, packages, SBOMs, sums into dist/ (this machine's architecture)
just release-smoke [VERSION]             # install the packages in containers, build and run the images
just release-images-rehearsal [VERSION]  # push the images to a throw-away registry, pull and describe them
```

The scripts are in `tools/release/`: `drivers.tsv` (the table), `build.sh`, `native.sh`, `package.sh`, `check-dist.sh`, `check-lambda-zip.sh`, `smoke.sh`, `images.sh`, `evidence.sh`, `candidate-*.sh`, `publish.sh`; the Lambda zips are written by `tools/lambdazip`.

## Why not GoReleaser

sluis generates a GoReleaser configuration from its tree and builds its packages with its own tool. atoom has one table of its drivers, blocks and programs, and one exception that no single build stage can hold (the card driver is built on two native hosts), so the same table drives plain scripts for the build, the tarballs, the packages (nfpm) and the images, and nothing is generated that could drift. What is the same as in sluis: the build once and promotion by hash, static musl through zig, `cargo auditable`, syft, the sums, the draft-then-publish order, the candidate and its mutants, the native build for the C library.
