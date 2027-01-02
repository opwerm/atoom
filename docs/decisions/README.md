# Decision records

Short records of what was decided for this repository. Each record stands alone: its status and date, the context, the decision, the consequences, and the roads not taken.

## The rule for changing a record

The records were rewritten once, in a clean state, on 2026-11-21, so that each says the current decision without the history of its amendments. From that rewrite on they are **append-only**: a decision that changes is a new record that supersedes the old one, and the old one moves to [archive/](archive/) with its number and a link to its successor. A typing error or a broken link may be fixed in place. The history before the rewrite is in git.

## Records

| Record | Decision | Date |
| --- | --- | --- |
| [0001](0001-purpose-and-name.md) | Purpose and name | 2026-11-18 |
| [0002](0002-ports-and-drivers-over-connectrpc.md) | Ports and drivers, extensible, over ConnectRPC | 2026-11-18 |
| [0003](0003-libraries-with-thin-dependencies.md) | Libraries with their own thin dependencies and documentation | 2026-11-18 |
| [0004](0004-multi-architecture.md) | Every library builds and tests on more than one architecture | 2026-11-18 |
| [0005](0005-one-version-for-the-repository.md) | One version for the whole repository | 2026-11-18 |
| [0006](0006-driver-research-lives-here.md) | Research about drivers lives here, next to the driver | 2026-11-18 |
| [0007](0007-release-management.md) | atoom releases the driver binaries, packages and images; no charts | 2026-11-20 |
| [0008](0008-blocks.md) | Blocks: contracts built from other ports (Amended 2026-12-31: quota does not move into atoom) | 2026-11-20 |
| [0009](0009-connectrpc-in-process.md) | Always the ConnectRPC contract, also in one process | 2026-11-20 |
| [0010](0010-distribution-per-driver-and-lambda.md) | Every driver is distributed in every shape it can run in, Lambda included | 2026-11-20 |
| [0011](0011-cedar-as-a-library.md) | Cedar is used as a library; atoom shares how policies load and the tests | 2026-11-20 |
| [0012](0012-store-durability.md) | One store interface for durable and temporary data; a driver declares its durability | 2026-11-20 |
| [0013](0013-what-moves-from-sluis.md) | What moves from sluis into atoom, and what goes to truvity/audit | 2026-11-20 |
| [0014](0014-what-atoom-proves.md) | What atoom proves, and what each consumer proves | 2026-11-19 |
| [0015](0015-versioning-and-consumption.md) | Versioning and consumption | 2026-11-21 |
| [0016](0016-the-key-port-signs-digests.md) | The key port signs digests and returns the plain signature; envelopes belong to the blocks | 2026-11-22 |
| [0017](0017-the-memory-store-is-lossy.md) | The memory store declares `lossy` (partly supersedes 0012) | 2026-11-22 |
| [0018](0018-a-hosts-rule-on-the-socket-guard.md) | The socket guard runs a host's rule and tells it of refusals; the restart back-off is socket plumbing | 2026-11-22 |
| [0019](0019-the-policy-bundle-and-its-loader.md) | The signed policy bundle, its loading rules and the loader in Go and Rust | 2026-11-24 |
| [0020](0020-the-token-block-is-stateless.md) | The token block signs through seal and is stateless; the rotation ring is a step of its own (partly supersedes 0008) | 2026-11-25 |
| [0021](0021-drivers-know-no-deployment-shapes.md) | Drivers and libraries know no deployment shapes; hosts decide | 2026-11-25 |
| [0022](0022-the-blocks-order-after-0-7-0.md) | The order of the blocks phase after 0.7.0; audit on Lambda through an in-process `transport/sqs` that survives redelivery (its order superseded by 0023) | 2026-11-25 |
| [0023](0023-session-to-done-first.md) | session to done first: B9's session parts lead the order; AppConfig before SSM; `transport/nats` joins B9; no Lambda zip for an in-process Go driver | 2026-11-25 |
| [0024](0024-the-rotation-ring-of-the-token-block.md) | The rotation ring of the token block: slots, states and a ring item on the store port | 2026-11-25 |
| [0025](0025-generic-blob-transport-and-index.md) | Generic blob, transport and index contracts: the host declares its pointers, its payload and its columns | 2026-11-25 |
| [0026](0026-one-yubikey-driver-over-direct-usb.md) | One YubiKey driver, over direct USB, with the policy declared by the host | 2026-11-26 |
| [0027](0027-a-network-listener-with-tls-and-workload-identity.md) | A network listener for the socket: TLS, and a workload-identity authenticator (Kubernetes projected ServiceAccount tokens) | 2026-11-30 |
| [0028](0028-the-state-block-and-its-registry-of-kinds.md) | The `state` block: a Rust library with a registry of kinds that each product declares, hooks for the host's rules, and counters as a later slice | 2026-11-30 |
| [0029](0029-the-postgres-store-driver.md) | The PostgreSQL store driver: its tables, its guard, its change log and its connection | 2026-11-30 |
| [0030](0030-a-kind-of-either-scope.md) | A kind of either scope: `SCOPE_EITHER`, for a kind of a tenant that is also written with none (partly supersedes 0028) | 2026-11-30 |
| [0031](0031-an-allow-to-the-callers-own-ids.md) | An allow to the caller's own ids: the rules hook of the state block narrows a call per caller, kind and verb (partly supersedes 0028) | 2026-12-01 |
| [0032](0032-signed-config-and-secrets-in-the-state-block.md) | Signed config and secrets in the state block: the shared verifier `signed`, config items as JSON typed and validated by a Protobuf message, secret names derived from the kind and the id (partly supersedes 0028) | 2026-12-02 |
| [0033](0033-the-card-driver-lives-in-atoom.md) | The card driver that a person-present host needs lives in atoom: `key/yubikey` (replaces 0026's working name `key/pivusb`), its card contract `atoom.key.card.v1alpha1` `CardService`, its choice of card by serial and a closed card (partly supersedes 0026) | 2026-12-03 |
| [0034](0034-step-b10-store-valkey-is-dropped.md) | Step B10, `store/valkey`, is dropped: no consumer keeps its sessions in Valkey (partly supersedes 0012) | 2026-12-03 |
| [0035](0035-the-export-block.md) | The `export` block: the mechanics of sluis's exporter, over the state block and the destination port, with the documents built by the host | 2026-12-03 |
| [0036](0036-store-port-parity-with-sluis-v1.md) | Store port parity with sluis v1: what the store port and the state block cover, the gaps, and a change log on DynamoDB | 2026-12-03 |
| [0037](0037-driver-selection-and-registration.md) | Driver selection and registration: a host binds drivers by name from a registry it builds, checks each binding at start, and keeps its presets | 2026-12-03 |
| [0038](0038-how-a-driver-runs-as-a-lambda-extension.md) | How a driver runs as a Lambda extension: an extension mode in the thin main (`ATOOM_<ID>_ARGS`, registered once its socket answers), one file in the zip, arm64 only, reproducible (partly supersedes 0010) | 2026-12-03 |
| [0040](0040-one-wrap-method-for-the-seal-block.md) | One wrap method for the seal block on every installation shape: ECDH P-384 through the key port, no symmetric mode, tenants kept apart by seal scopes | 2026-12-03 |
| [0041](0041-the-counters-of-the-state-block.md) | The counters of the state block: a counter kind kept in the temp or the durable store by its TTL, the verb `Count` with its ceiling, the counter read on `Item.counter`, the start refused over a store without `Add` (partly supersedes 0028) | 2026-12-04 |
| [0042](0042-the-lease-form-of-a-temp-kind.md) | The lease form of a temp kind: a version, the fencing token, that only grows, because the block keeps the expired item for a `lease_hold` the declaration names; a release by `DELETE` ends the lease and keeps the item (refines 0028) | 2026-12-06 |
| [0043](0043-a-scoped-handler-of-the-item-port.md) | A scoped handler of the item port: one tenant sees only the keys under its prefix, over any driver (accepted in part: built, the three questions at its end are open) | 2026-12-08 |
| [0044](0044-an-idempotency-key-on-add-and-count.md) | An idempotency key on `Add` and `Count`: a repeat adds nothing and answers the first answer; kept as long as the counter; a capability, never emulated (accepted) | 2026-12-10 |
| [0045](0045-release-tags-are-cut-by-the-release-bot.md) | Release tags are cut by the release bot, annotated and unsigned; the module tags are made by the release workflow; the heading of a release has the `v`; the signed hand-made tags stay as break-glass (partly supersedes 0007) | 2026-12-10 |
| [0046](0046-a-shared-remote-jwks-verifier-with-token-profiles.md) | A shared remote-JWKS verifier with token profiles: a new package `socket/jwks` of the `socket` module, standard library only; the caller sets the issuers, audience, algorithms, `typ`, lifetime and size; the fetch is hardened; `socket/satoken` is rebuilt on it (accepted) | 2026-12-15 |
| [0047](0047-socket-spiffe-follows-the-canonical-workload-name-form.md) | `socket/spiffe` follows the canonical workload name form, `spiffe://<trust-domain>/k8s/<cluster>/ns/<namespace>/sa/<sa>`, with the cluster in it; a breaking change of the next minor version (accepted; refines 0027) | 2026-12-15 |
| [0048](0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md) | A root layer: `Encrypt` and `Decrypt` with an encryption context (domain, installation, scope, purpose, generation), one root key per installation; a data key is one blob under the root, and card-direct stays for tier-0 hosts; a root never leaves its store (accepted; partly supersedes 0040; partly superseded by 0059) | 2026-12-16 |
| [0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md) | Keys that never leave a store: anchor purposes sign only with non-extractable keys, by rule; where each root runs; hardening of every process that holds opened keys; a minter that cannot `Decrypt` and a server that cannot `Encrypt`; alerts on the root (accepted) | 2026-12-16 |
| [0050](0050-working-keys-are-wrapped-and-the-token-blocks-ring-mints-its-own-generations.md) | Working keys are wrapped under the root; the token block's ring gets a "wrapped pair" source and mints a generation daily; the kid is the RFC 7638 thumbprint (accepted; amends 0020 and 0024) | 2026-12-16 |
| [0051](archive/0051-configuration-trusted-by-its-delivery-path.md) | Configuration trusted by its delivery path: a host may load a plain document with no publishers and no signature (`TrustSource`), or keep the signed mode; hosts choose, and the signed mode stays (superseded by 0052; archived) | 2026-12-17 |
| [0052](0052-configuration-is-never-signed-and-the-signed-mode-is-removed.md) | Configuration is never signed: the signed mode is removed from `policy`, `atoom-policy` and the state block; a loader reads the plain document its source serves, a JWS is refused, there is no `seq` floor; `GetSignedConfig` goes; the strict JSON reader moves to `strictjson`, and `signed` is removed; one breaking minor release (accepted; supersedes 0051; partly supersedes 0019, 0031 and 0032) | 2026-12-17 |
| [0053](0053-a-block-moves-in-at-its-second-consumer-its-origin-adopts-it-and-an-unused-piece-leaves-the-release-table.md) | A block moves in at its second consumer, its origin adopts it within two of its own releases, a helper with no contract moves in at its second copy, and a piece with no consumer at two consecutive releases is marked and leaves the release table; the Lambda zip of `store/memory` leaves now (accepted; amends 0008. Amended 2026-12-31: a written, named need counts as a user) | 2026-12-17 |
| [0054](0054-a-cgroup-that-cannot-swap-is-a-third-memory-path.md) | A cgroup that cannot swap is a third memory path: `harden.Process` accepts a cgroup v2 whose `memory.swap.max` (its own or an ancestor's) is 0 and whose `memory.swap.current` is 0, reported `cgroup-no-swap`, re-checked by the watcher; v1 and hybrid are refused (accepted; amends 0049) | 2026-12-18 |
| [0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md) | A key driver that opens working keys hardens its process: a key-port driver that serves a `ROOT` purpose with `decrypt` or `encrypt`, or a purpose with `agree` (the ECDH shared secret), hardens (the KMS driver's thin main, for such a declaration only; signing alone does not); a host that links one in process hardens its own `main`; both ends of the socket harden; the software driver is released for Linux only (accepted; amends 0049) | 2026-12-18 |
| [0056](0056-a-process-that-hosts-a-seal-block-hardens-and-the-token-ring-keeps-its-limits.md) | A process that hosts a seal block hardens, whatever the block is asked to do; `RevokeWrapped` takes the current and the next generation only; a wrapped pair signs on its node's own clock, an older pair stays active until its seal window ends, and a server falls back to it within `token.SealOverlap` when its seal block, behind in time, refuses the next generation; the ring compacts revoked entries, keeps at most 256 kids revoked ahead of time (the ring's own revoked keys do not count), forgets tombstones before a write fails and forgets a revoked pair after its window; a `Revoke` reaches the seal block even when the ring's write fails (accepted; amends 0024 and 0050, adds to 0049) | 2026-12-18 |
| [0057](0057-a-number-too-large-for-a-float-is-refused-by-both-readers.md) | A number too large for a 64-bit float (`1e400`) is refused by both strict JSON readers; Go parses each number to check its range, Rust already refused it; one that rounds to zero is read (refines the strict profile of 0019 and 0032) | 2026-12-18 |
| [0058](0058-the-declaration-of-purposes-is-read-strictly-and-a-der-signature-is-two-integers.md) | The declaration of purposes is read under the strict profile of a configuration document (`strictjson`), with every member's name spelt exactly; `signature.DERToRaw` reads `SEQUENCE { r INTEGER, s INTEGER }` and nothing else, as `crypto/ecdsa.VerifyASN1` does; both breaking | 2026-12-18 |
| [0059](0059-a-data-key-under-a-root-may-also-be-wrapped-for-a-recovery-recipient.md) | A data key under a root may also be wrapped for a recovery recipient: a host declares P-384 recovery keys, the `seal` block writes their wraps beside the blob and never opens them (accepted; partly supersedes 0048) | 2026-12-19 |
| [0060](0060-a-part-of-an-id-may-hold-a-colon.md) | A part of an id may hold a colon: a name that others already know, such as an OAuth client id, is the id of its item as it is (accepted) | 2026-12-24 |
| [0061](0061-modules-are-named-under-atoom-id.md) | Go modules are `atoom.id/<dir>` and Rust takes `https://atoom.id/git`; the repository stays on GitHub (partly supersedes 0015) | 2026-12-24 |
| [0062](0062-the-directory-is-a-connectrpc-port.md) | The company directory is a read-only ConnectRPC port with drivers (accepted; the port and three drivers built, no program of a driver) | 2026-12-24 |
| [0063](0063-the-repository-moves-to-opwerm.md) | The repository continues at `opwerm/atoom` with the same commits and tags; module paths do not change (partly supersedes 0061) | 2026-12-24 |
| [0064](0064-the-tenants-of-a-kind.md) | The tenants that hold a kind are listed by `ListTenants` of the state block, under a verb of their own | 2026-12-24 |
| [0065](0065-reading-a-whole-store-and-restoring-it.md) | A whole store is read and restored: `ListTenants`, `Restore` at the versions items had, off until a host turns it on, and `Export`, one consistent copy | 2026-12-24 |
| [0066](0066-the-card-service-sets-up-one-card-under-the-hosts-rule.md) | The card service of `key/yubikey` sets up one card, under the host's rule and with the host's management key | 2026-12-25 |
| [0067](0067-search-is-a-port-of-its-own-beside-index.md) | Search is a port of its own beside `index`: full-text search over documents that change, one Go engine for SQLite, PostgreSQL and later rqlite, with `Erase` | 2026-12-24 |
| [0068](0068-convert-is-a-port.md) | Converting a file to text is a port, `convert`: bytes in as a stream, pieces with their place out, outcomes kept apart; the host owns the queue and the text; atoom ships no image with Poppler | 2026-12-25 |
| [0069](0069-a-language-or-vision-model-is-a-port.md) | Asking a language or vision model is a port, `model`: one question a call, pictures as a stream, outcomes kept apart; the call says how far its input may travel; the host owns the queue and the money | 2026-12-25 |
| [0070](0070-the-card-service-proves-a-puk-and-is-a-go-interface.md) | The card service proves a PUK, and is also a Go interface (adds to 0066) | 2026-12-25 |
| [0071](0071-ai-is-a-port-for-each-task.md) | AI is a port for each task, not a port `model`: the driver holds the model, the instructions and the checks; a new port `describe`; scans are drivers of `convert` (partly supersedes 0069, adds to 0068; speech moved by 0074) | 2026-12-25 |
| [0072](0072-the-aws-drivers-are-one-program.md) | The AWS drivers are one program, `atoom-aws`: one configuration file, one socket per instance, keys refused beside other drivers unless said, one layer and one image (accepted; sections 1 to 7 built, section 9 not designed) | 2026-12-25 |
| [0073](0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md) | Notices and questions are two ports, `notify` (send only, named templates) and `ask` (one answer, never a proof), and Telegram is a module with drivers for bots (accepted; the two ports, the mail driver and the bot drivers built, the library `login` still a proposal) | 2026-12-25 |
| [0074](0074-voice-is-a-port-of-its-own.md) | Voice is a port of its own, `transcribe`: `convert` answers by page, `transcribe` by time and language (partly supersedes 0068 and 0071) | 2026-12-25 |
| [0078](0078-embed-and-rerank-are-two-ports.md) | Embed and rerank are two ports for a search by meaning; the host keeps the vectors; a `space` says which may be compared; "the server is away" and "it failed on this input" are two reasons in every AI port (accepted; the two ports and their `openai` drivers built) | 2026-12-26 |
| [0079](0079-the-key-and-seal-contracts-do-not-break.md) | The key and seal contracts do not break: wire, behaviour, refusal words, keyed hashes and stored forms; a break is a new package beside the old one (partly supersedes 0015) | 2026-12-27 |
| [0080](0080-the-pin-release-is-a-contract-of-its-own.md) | The PIN release is a contract of its own, `atoom.key.pinrelease.v1alpha1`, and the key contract names no product | 2026-12-27 |
| [0081](0081-sealed-files.md) | Sealed files: the form is age, with a recipient for a pair of keys (ML-KEM-1024 with P-384) and one for the seal block, and newer headers beside the file | 2026-12-27 |
| [0082](0082-encryption-that-a-host-does-not-notice.md) | Encryption that a host does not notice: a sealing layer over the file port, none over the item port for now, exports as sealed files, a wrap of the seal block for the pair, and what a change of key provider costs | 2026-12-27 |
| [0083](0083-the-root-of-an-installation-without-a-cloud-key-service.md) | The root of an installation without a cloud key service: a sealed root is the normal one, a software root is a named exception with an end, and a root driver over `Seal` and `Open` | 2026-12-27 |
| [0084](0084-the-driver-makes-the-request-id.md) | The driver makes the id of a PIN release request, and the host's rule gets the digest of its text (partly supersedes 0080) | 2026-12-27 |
| [0085](0085-one-program-for-every-installation-shape.md) | One program for every installation shape: Lambda is recognised once, in the main; the one hardening step that Lambda refuses may be missing there when the settings allow it; no Lambda zip of `key/software` (amends 0038, 0049, 0055) | 2026-12-27 |
| [0086](0086-a-program-brings-its-own-list-of-fields-to-the-policy-loader.md) | A program can bring its own list of fields to the policy loader: a policy that reads a field no request can have is refused, and a decision has three answers | 2026-12-27 |
| [0087](0087-an-answer-that-only-repeats-itself-is-ended.md) | An answer that only repeats itself is ended early: the client reads it in pieces and hangs up, the good start is kept, and a scan says `text_unread` | 2026-12-28 |
| [0088](0088-a-picture-is-an-input-of-embed.md) | A picture is an input of `embed`: a call of its own that streams one picture, vectors in the space of the texts, and a check of its own | 2026-12-28 |
| [0089](0089-a-log-of-files-that-never-change-is-copied-in-order.md) | A log of files that never change is copied in order: a library over the file port with three words for how safe a file is, and a receiver that lets a machine only add | 2026-12-28 |
| [0090](0090-vectors-beside-the-word-search-in-postgresql.md) | Vectors beside the word search, in PostgreSQL: a small port in the search's own package, under the same grant and filters, exact by default | 2026-12-28 |
| [0091](0091-office-files-are-read-with-a-reader-of-our-own.md) | Office files are read with a reader of our own: zip and XML from Go's standard library, one child for each file, and a mark for what is not read | 2026-12-28 |
| [0092](0092-a-program-opens-its-sealed-keys-once-at-its-start.md) | A program opens its sealed keys once, at its start: the library `key/sealed`, and `serve --settings`, `seal-key` and `seal-root-version` in `key/software` | 2026-12-28 |
| [0093](0093-large-files-are-a-port-of-their-own.md) | Large files in several stores are a port of their own, `largefile`, with streams and a file that is never replaced (step 1 built) | 2026-12-28 |
| [0094](0094-a-key-driver-over-openbao-transit.md) | A key driver over OpenBao's Transit engine: keys the deployment makes, no key agreement, the data key pair made in the driver | 2026-12-28 |
| [0095](0095-telemetry-with-the-official-libraries.md) | Telemetry with the official OpenTelemetry libraries, in mains and hosts alone: nothing leaves without an address, traces are off, programs that use keys never send | 2026-12-29 |
| [0096](0096-what-the-store-holds-is-data-never-a-proof.md) | What the store holds is data, never a proof: a wrap proves its maker, and an entry of a ring carries a keyed hash | accepted |
| [0097](0097-a-sealed-key-can-prove-who-made-it.md) | A second form of `key/pair` that proves to the recipient which pair made a sealed key | accepted |
| [0098](0098-a-page-is-cut-into-blocks-before-it-is-read.md) | A scanned page is cut into blocks by a layout server before a model reads it, one block at a time: the driver `convert/scan-blocks` | 2026-12-30 |
| [0099](0099-data-keys-under-the-root.md) | Data keys as blobs under the root, with a right that cannot make a signing pair | 2026-12-30 |
| [0100](0100-which-generation-of-a-data-key-is-current.md) | Which generation of a data key is the current one: near enough to the ones below it, and a rotation that says whether it is finished | 2026-12-30 |
| [0101](0101-the-transcribe-port-says-where-speech-has-no-text.md) | The transcribe port says where speech was heard and has no text, and whether the engine reports it at all | 2026-12-30 |
| [0102](0102-a-key-in-a-file-that-a-passphrase-locks.md) | A software key in a file that only a passphrase opens: an age file with one scrypt stanza, one key per file, the package `key/software/lockedfile` | 2026-12-30 |
| [0103](0103-the-wraps-of-a-store-in-a-file.md) | The wraps of a store in a file: its own form, checked with no private key and no store; an export beside a running host; an import into an empty store only, behind a marker | 2027-01-02 |
| [0104](0104-a-request-with-an-unknown-name-is-refused.md) | A request with a field or an enum value that its contract does not declare is refused (`unknown_name`), by default for every contract but key and seal | 2027-01-02 |
| [0105](0105-the-start-of-a-program-is-in-common-start.md) | The start of a program is in `common/start`: memory limit, wait, health answers and the ordered stop, and `socket.WaitFor` | 2027-01-02 |
| [0107](0107-a-look-at-one-card-is-a-handle-in-go.md) | A look at one card is a handle in Go: no proto, it only reads, the USB port alone may name the card, and no firmware floor | 2027-01-02 |

0039 is not used.

## Renumbered in the clean rewrite of 2026-11-21

No record was renumbered, merged, split or dropped: 0001 to 0013 keep their numbers. Two records are new: 0014 and 0015. They collect what the plan said in prose about what atoom proves and about versioning and consumption (section 8).

| Old | New | Note |
| --- | --- | --- |
| 0001 to 0013 | 0001 to 0013 | same subjects; amendments folded in; the block `keyring` is `seal` |
| in the plan, what atoom proves | 0014 | new record |
| in the plan, section 8 | 0015 | new record |

## Archive

[archive/](archive/) holds one record: 0051, superseded as a whole by 0052. 0019 and 0032 are partly superseded by 0052 (the signed document and its verifier), and 0031 (its rule for `GetSignedConfig`) by 0052. 0012 is partly superseded by 0017 and (its Valkey item) by 0034, 0008 by 0020, 0022 (its order) by 0023, 0028 (its two scopes) by 0030, 0028 (the rules hook's answer) by 0031, 0028 (its JSON Schema and the verifier through `policy`) by 0032, 0028 (a counter kind over a driver without `Add`) by 0041, 0026 (its working name `key/pivusb` and the place and name of the card administration service) by 0033, 0010 (the architectures of the Lambda zip and its test on real Lambda) by 0038, 0040 (its "no symmetric mode" and its "no key-port call that makes a data key") by 0048, 0048 (that only a holder of the root is a recipient of a data key) by 0059 and 0007 (the signed tag made by hand, and the ruleset that lets only the owner create it) by 0045, 0007 (no unit and no script in a package, for `atoom-aws`) by 0072, 0080 (the request id of its `Begin`) by 0084; each stays in place with a note in its status.
