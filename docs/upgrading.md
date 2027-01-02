# Upgrading: what each release asks of you

Find the version you run and the version you want, and go through every row between them, the row of the new version included, from the oldest to the newest. "May be skipped" says whether you can go past a release without installing it, but what its row asks of you still has to be done. Under "Stored data", "not changed" means that what atoom stored before keeps its form, so an older version can still read it.

The full list of changes is in the [changelog](../CHANGELOG.md). The table starts at v0.24.0.

## The releases

| Version | Stored data | You must do something | May be skipped | Security repair |
| --- | --- | --- | --- | --- |
| 0.48.0 | Not changed. | `key/yubikey`: a call that answered "empty", "absent" or "locked" for a card that broke off its answer now fails: `internal`, reason `store`; `Ensure`: `failed_precondition`, reason `card`. `transport/nats`, a host with its own connection: add `natsgo.ReconnectBufSize(-1)` to it, else a publish that nats.go took as the connection was lost is sent after the reconnect, and the driver logs one warning. With it your own publishes and requests on that connection fail at once while it is away. A caller of `Emit`: during a cut the answer now comes at your deadline, not at once. The `transport/nats` main now exits with status 1 when nats.go closes its connection for good: run it under a supervisor that starts it again. | Yes | No |
| 0.47.0 | Not changed. | A request with a field or an enum value that the contract does not declare is now refused, `invalid_argument`, reason `unknown_name`, for every contract but key and seal ([refusals](../common/docs/refusal.md#a-name-that-the-contract-does-not-declare)): **update the server before the caller.** Before you update a server, look for callers that send a name it does not have. A host that you build and that cannot wait passes `codec.IgnoreUnknown()`; a released program has no switch, so update its callers after it, or keep it at the older version for now. A sender that still fills `usage` of the transport port's `Message`, a field the contract has reserved, is now refused. A server that is rolled back after its callers have moved refuses them until it is rolled forward. A handler of your own built with `codec.HandlerOptions` becomes strict; a handler of the key or seal contract takes `codec.CoreHandlerOptions`. A Rust host of `atoom-socket` becomes strict through `serve`, `serve_tls` and `in_process`; it turns that off with `with_unknown_names(UnknownNames::accept())`, adds `UnknownNames` to a `ConnectRpcService` of its own, gives the descriptor set of its own contracts to have them checked, and builds with `protoc` ([what a host adds](../socket/docs/host.md#unknown-names-in-a-request)). Your own driver: run its conformance kit again; every kit but those of key and seal has a new case. A Go host that gives its own `sqs.API` (a wrapper or a fake) answers `SendMessage` with `MessageId` and `MD5OfMessageBody`, else every `Emit` is `unavailable`, reason `engine`. Your own store driver: run the item kit again; a page token that no item has must list every greater key. | Yes | No |
| 0.46.0 | Not changed. | `transport`: a Rust server of the port adds `capabilities`, and so does a Go server or a wrapper that does not embed the generated handler; `transport/spool` refuses an empty emitter name. A Go type of yours that implements `TransportServiceClient` or `TransportServiceHandler`, a test double for one, adds `Capabilities` too; code that builds a `Case` of `transport/conformance` gives its new field `skipped`. `transport/nats` refuses an emitter name with white space at either end, with a control character, or that is not UTF-8. Cut the line end of a name that you read from a file: with a fixed `Emitter` (`--emitter`) that has one, `New` returns an error and the program does not start. A message id of that kind is refused at `message.id`, `invalid_argument`, reason `schema`. `transport-sqs` and `transport/sqs` refuse a name that is not UTF-8 or that holds a control character other than tab, CR and LF, U+FFFE or U+FFFF, and do not start with such a fixed one. The `transport/spool` main does not start with an `--emitter` that makes every name longer than 255 bytes. `blocks/seal`, and `blocks/token` with a ring: security repair, please update. [About this repair](security-0.38-0.42.md). A `Mac` of a purpose with `CallerGeneration` no longer writes a new key over a wrap it does not trust; a host that relied on that sets `ReplaceUntrusted` on the purpose ([proven wraps](../blocks/seal/docs/seal-block.md#proven-wraps)). `blocks/token`: a data key of the ring's proofs that does not open is put right or removed at the seal block, a run with `EntriesUnproven` no longer writes over it. The sign of such a key: `Mac` is `unavailable`, reason `wrap` (at the token block, reason `seal`). Then look at the fact `wrap.untrusted`, the installation name and `FormerMakers`. Update every instance that shares a store: an earlier version still writes over. If you run `Rewrap` with `remove_unlisted` on a timer: where this instance's own first-form wrap of a key does not open, it now answers an error at every pass until the key is repaired ([removing a recipient](../blocks/seal/docs/seal-block.md#removing-a-recipient)). `transport-sqs` and `transport/sqs`: the largest message is smaller, 196401 octets by default (it was 196608); a sender that makes larger ones makes them smaller, and a host that set `MessageMax` over 786225 sets it lower. A new refusal, `unavailable`, reason `importing`, comes while an import of a file of wraps is not finished: update every instance that shares a store before a first import, and stop every instance before the store is emptied: one that runs goes on to open, hash and seal without looking ([while a store is imported](../blocks/seal/docs/seal-block.md#while-a-store-is-imported)). If you use `blocks/seal` over `store/dynamodb`, give the role of the host `dynamodb:ConditionCheckItem` before the update: without it a first make on an empty store, an `Erase`, and a `Rewrap` that writes or removes a wrap are refused ([the driver](../store/dynamodb/README.md)). **Breaking at the limit:** a first make of a data key on an empty store takes at most 99 recipients over DynamoDB (100 before) and 127 over a driver with the port's 256 operations (128 before), and a `Rewrap` over DynamoDB takes 99 (100 before); keep a list for DynamoDB at 99 or less. If your list is longer, take recipients out of it or use a store that takes more ([the most recipients](../blocks/seal/docs/seal-block.md#the-most-recipients)). The [changelog](../CHANGELOG.md) has each change in full. | Yes | Yes |
| 0.45.0 | Not changed. | Password, token, PIN and passphrase files are read by [one rule](../common/README.md): one line end is cut, and what is left is not empty, is one line with no zero byte, in a file of at most 64 KiB; check your files for blank lines and for spaces or tabs at their ends. A duration of `0` now means the default where it was refused; the Rust programs write a duration as in Go, and refuse one above about 2562047h. A `page_size` below 0 is `invalid_argument`, reason `argument`, field `page_size`, in every port: change a caller that matches the old reason, and run the kit of your own driver again. `transport/nats`, `transport/spool` and `transport-sqs`: the emitter name has no default, give it (`--emitter`, or the setting `emitter`); `nats --role receive` takes none. `store/postgres`, `search/postgres` and `largefile/postgres` use pgx 5.13.0: a client certificate named by a connection string, by `PGSSLCERT` and `PGSSLKEY` or in `~/.postgresql` must stay readable, and is lost without an error if you replace `TLSConfig`; with `prefer` and no `Host` from the settings, a certificate file that cannot be read at that moment makes pgx try without TLS (with `Host`, `prefer` uses TLS only). `policy` in Rust: a `match` over all of `LoadError` needs an arm for `Start`. The release has no Lambda extension zip of `store/memory`. The [changelog](../CHANGELOG.md) has each change in full. | Yes | No |
| 0.44.0 | Not changed. | `socket` and `key/yubikeypiv`: security repair, please update. A server now limits its connections, streams and slow answers; the defaults fit most hosts. Look at [the limits and how to choose them](socket-guard.md#the-limits-of-a-connection) when a client holds more than 100 long streams on one connection, when many hundred clients connect at the same moment, or when a client may take nothing of an answer for more than 2 minutes. Your own `Authenticator` must not read the body of a request. `model/openai`: the log has a new field, `cut_end`. `store/postgres` and `search/postgres`: security fix, please update. If you set `Host` (`--host`), with or without a connection string or `PG*` variables ([README](../store/postgres/README.md#connecting)): `sslmode` and the name that `verify-full` checks now always belong to that host; a connection that the server or its certificate does not allow is refused; with `prefer`, the default, the driver then uses TLS only; a server without TLS needs `sslmode=disable`; a password file (passfile) is searched with the host, port, database and user of the settings; use `verify-full`, or the TLS files of the settings, to check the server. | Yes | Yes |
| 0.43.2 | Not changed. | `transcribe/openai`: a FLAC, MP4 or WebM file that the server refuses can now be `broken` where it was `killed` or `engine`. Its `build` changes, so what you keep by `build` may be made again; put the revision of the server's image into [`--engine-version`](../transcribe/openai/README.md#the-server). Recordings that you keep as refused with `kind` can be sent again: a wrong name or an ID3v2 tag may no longer refuse them. | Yes | No |
| 0.43.1 | Not changed. | Nothing. | Yes | No |
| 0.43.0 | Not changed. | `key/service`: if your code looks for the reason `store` when a call runs out of time, look for `slow`. `policy` on AWS Lambda: [call `ReloadIfDue`](../policy/docs/policy-loader.md) (Rust: `reload_if_due`) at the start of each invocation. `transcribe/openai` and the speech client of `model/openai`: `build` changes, so what you keep by `build` is made again. | Yes | No |
| 0.42.0 | Not changed. | `blocks/seal`: security repair, please update. [Update every instance that shares a store](#blocksseal) in one go, then rotate each seal purpose once in every scope that has a key, and look at `finished` in the answer. Do not rotate a MAC purpose whose hashes you keep: [a rotation changes them](../blocks/seal/docs/seal-block.md#a-rotation-changes-keyed-hashes). `Seal` and `Mac` can now wait for a `Rotate`. [About this repair](security-0.38-0.42.md). | Yes | Yes |
| 0.41.0 | Changed: [the tables of `largefile/postgres`](#largefilepostgres). A version before 0.41.0 does not start on them. Large files sent in pieces are new; reading them with an older version was not tried. | `largefile`, `blocks/seal`, `socket`, key drivers and your own key driver: [see what changes](#0410-the-details). | Yes | No |
| 0.40.1 | Not changed. | `blocks/seal`: security repair, please update. Update every instance that shares a store. [About this repair](security-0.38-0.42.md). | Yes | Yes |
| 0.40.0 | Not changed. | `blob/copies`: `FindGone` stops with `ErrMuchGone` once it has found 100 copies gone. Take the position it returns when it differs, also with an error; a store without `Finder` no longer has sizes judged. `transcribe/openai`: the `Retry-After` of a 429 is now the `retry_after_ms` of the refusal. | Yes | No |
| 0.39.0 | Not changed. | Nothing. | Yes | No |
| 0.38.0 | Changed when you make the move of [`blocks/seal`](#blocksseal). A version before 0.38.0 does not open what is sealed after it. | `blocks/seal` and `blocks/token`: security repair, please update. The update alone does not switch the repair on: make [the move of the seal block](#blocksseal), and with a ring [that of the token block](#blockstoken). `convert/office`, `key/yubikeypiv`, Go hosts and programs: [see what else changes](#0380-the-details). [About this repair](security-0.38-0.42.md). | Yes | Yes |
| 0.37.0 | Not changed. | Token and password files: one that had no size limit before is now refused above 64 KiB. | Yes | No |
| 0.36.0 | Not changed. | `convert/scan-openai`: if you look for `text_cut` to find a missing part, look for `text_unread` too; its `build` changes. After a hang-up `usage` is unset. With a money limit, or a server that cannot answer in pieces, set [`--keep-loops`](../convert/scan-openai/README.md#a-model-that-repeats-itself). | Yes | No |
| 0.35.0 | Not changed. | `policy` in Go: a policy with several networks in one `isInRange` is now refused; rewrite it. `policy` in Rust: `Fault::rule` is now a `Cow<str>`. | Yes | No |
| 0.34.0 | Not changed. | Nothing. | Yes | No |
| 0.33.0 | Not changed. | PIN release, hosts of `describe`, `convert` and `transcribe`, and `key/software` on Lambda: [see what changes](#0330-the-details). | Yes | No |
| 0.32.0 | Not changed. | `convert/pdf`: its `build` changes, so text you keep by `build` counts as read by another build; the text of a file read from page 1 is the same. If you start to call `Draw`, [give its container more memory](../convert/pdf/README.md#memory-of-the-container). | Yes | No |
| 0.31.0 | Not changed. | AWS drivers, `transport-sqs` and `convert`: [see what changes](#0310-the-details). | Yes | No |
| 0.30.0 | Not changed. | `key/yubikey` with the card service on: your rule is now asked about a new verb, `CheckPuk`, so a rule that allows every verb allows it. It also sees `Replace` and `Remove` of a `WriteCertificate`. | Yes | No |
| 0.29.0 | Not changed. | Nothing. | Yes | No |
| 0.28.0 | Not changed. | `blocks/state` with your own rules hook, `key/yubikey`, and your own driver: [see what changes](#0280-the-details). | Yes | No |
| 0.27.1 | Not changed. | Security repair, please update. A server you build from the generated code yourself: add `codec.HandlerOptions()...` (Go) or `atoom_socket::NoEcho` (Rust). Your own driver: run its conformance kit again, which has a new case. | Yes | Yes |
| 0.27.0 | Not changed. | Images: pull `ghcr.io/opwerm/atoom-<id>`; those of 0.26.0 and before stay under `ghcr.io/truvity/`. Check an attestation with `--repo opwerm/atoom`. `blocks/state` with your own rules hook: a rule that allows every verb that does not write now allows `ListTenants`. | Yes | No |
| 0.26.0 | Not changed. | Nothing. | Yes | No |
| 0.25.0 | Not changed. | `key/awskms`: a KMS access denial is now `permission_denied`, reason `denied`, not `internal`, reason `store`. `blocks/seal` in its own process: run it and the token server on this release. | Yes | No |
| 0.24.0 | Not changed. | Go: replace `github.com/truvity/atoom/` with `atoom.id/` and run `go mod tidy`; in the same step, update every library you use that itself uses atoom. Rust: take the crates from `https://atoom.id/git`. See [Upgrade (breaking)](../CHANGELOG.md#upgrade-breaking). | Yes | No |

## 0.41.0: the details

- `largefile/postgres`: [run migration 2](#largefilepostgres).
- `largefile/s3`: uploads in pieces are on by default and [need more rights and a lifecycle rule](../largefile/s3/README.md#in-pieces), or set `"pieces": false`.
- `largefile/fs`: takes uploads in pieces without being asked. The program removes an unfinished upload after 7 days without a write or a resume (`--unfinished-after`; 0 never). A Go host sweeps only when it calls `Sweep`.
- `blocks/seal`: a list of recipients that does not answer in time is `unavailable`, reason `recipients`, not `deadline_exceeded`. A `Mac` that found no key at every look is `unavailable`, reason `stale`, not `permission_denied`, reason `create`.
- Key drivers: a blob that is too long, or under a retired OpenBao key version, is refused as `blob`.
- `socket`: `DialTLS` now gives up on a dial after 10 s (`DialTimeout`).
- Your own key driver: the key kit needs one more root, `conformance-root-data`.

## 0.38.0: the details

The moves of [`blocks/seal`](#blocksseal) and [`blocks/token`](#blockstoken) have their own sections.

- `convert/office`: `memory_bytes` is at least 128 MiB.
- `key/yubikeypiv`: no log line any more for a key operation that went well.
- A Go host that links `expvar`: register `"/"` on the default mux before `harden.Process`, not after.
- Released Go programs: they no longer have the debug pages of `golang.org/x/net/trace`.

## 0.33.0: the details

PIN release (`key/yubikeypiv`, `key/yubikey`), which [has a contract of its own now](decisions/0080-the-pin-release-is-a-contract-of-its-own.md):

- Update carriers and drivers together, because the old calls are gone. A driver without a PIN now answers `unimplemented`.
- The reason `key_plan` is now `peer_keys`, and a host's `PeerKeys` is `PeerKey(ctx, node)`. A host's `Allow` takes a `releaser.ReleaseRequest`.
- A host of `key/yubikeypiv` that sets `PeerKeys` also sets `Options.Allow` and calls `Host.ServeRelease`, or the driver does not start.
- `key/yubikeypiv`: a released PIN that was sent to the card and got no answer stops the PIN release, until a person unlocks the board.

Hosts of `describe`, `convert` and `transcribe`:

- `engine` now means only that the engine or the model server cannot work now. Pause the task on it and count nothing.
- `killed` is now what failed with nothing to say why, also an oversized answer (`bound` before). Before you count it, send a small sample that you know is good; if that fails too, count nothing.
- A token file that cannot be read is `denied`, not `engine`.
- While a driver is older than the host, keep counting `engine` for each input. A host of `describe` built with an earlier release must take the new version to count `killed` as a limited retry.

`key/software` on Lambda: there is no extension zip any more. It could not start there.

## 0.31.0: the details

AWS drivers, whose six executables are gone:

- Run `atoom-aws serve --config FILE` in their place. [The table of the changelog](../CHANGELOG.md#v0310---2026-12-26) says where each flag went.
- An endpoint override from the environment or the shared config is refused at start unless the entry has `endpoint`.
- On Lambda, set `ATOOM_AWS_ARGS` and use `extensions/atoom-aws`. The socket paths are those of the file, no longer `/tmp/atoom/<id>.sock`.
- A key driver beside another driver in one process needs `"keysWithOtherDrivers": true`.
- `transport-sqs`: an empty `emitter` now means `local`.

`convert`:

- Voice has left the port. Remove its fields if your code names them.
- A handler now reads at most 4 MiB of one message.
- `convert/pdf`: its `build` changes, so you may convert your PDF files again.

## 0.28.0: the details

- `blocks/state` with your own rules hook: a rule that allows every write now allows `Restore`, a rule that allows every read now allows `Export`, and a rule for `ListTenants` by the empty tenant must name `EVERY_TENANT`.
- `key/yubikey`: the card checks every `Unlock`, so a wrong PIN is refused also while the PIN is verified. With one try left or none, a held PIN is wiped and not sent (`pin_retries`, `pin_blocked`). A key whose attestation the card did not give is refused with `attestation_unread`.
- Your own driver: if it implements the store or state service, add `Restore` and `Export`. If it builds a conformance `Claims` with all its fields, add the new ones.

## `blocks/seal`

From a version before 0.38.0, in this order:

1. Update every instance that shares a store, in one go, with `Options.Wraps` set to `WrapsFirstForm`; it has no default any more. Until all are updated, change no list and no least generation, and rotate only on an updated instance. Then rotate each seal purpose once in every scope that has a key, and look at `finished` in the answer. Do not rotate a MAC purpose whose hashes you keep: [a rotation changes them](../blocks/seal/docs/seal-block.md#a-rotation-changes-keyed-hashes).
2. Change all instances to `WrapsProven` together, with a short stop. Your own key driver must accept its own public key in `Ecdh`: run the key kit before.
3. Seal again the values that live long.

With a token ring, follow the order under [`blocks/token`](#blockstoken). Read [Moving to proven wraps](../blocks/seal/docs/seal-block.md#moving-to-proven-wraps) before step 2: keyed hashes change, and old values need `OpenFirstFormUntil` to open.

If you run 0.38.0 or later and go to 0.42.0 or later, only step 1 applies, and you keep the form of wraps you already use.

From 0.42.0, [which generation is the current one](../blocks/seal/docs/seal-block.md#which-generation-is-the-current-one) has changed:

- With `MinGeneration`, or when the newest generation that a process has taken is gone, `Seal` and `Mac` are `unavailable`, reason `rotate`, until a `Rotate`. A host that offers no `Rotate` should offer it to its operator.
- Look at `finished` in the answer of a rotation. The reasons `rotate` and `held` are new.
- A number that comes from the rotation of one scope goes into that scope's `ScopeMinGeneration`, not into `MinGeneration`, which counts for every scope.

Data keys under the root (from 0.41.0) are a choice, not an upgrade step. What was sealed under wrapped keys no longer opens after [that change](../blocks/seal/docs/seal-block.md#moving-to-data-keys-under-the-root).

## `blocks/token`

For a ring that has no proofs yet (a version before 0.38.0):

1. Update the seal block that serves the ring. It declares the new purpose `ring-entry`, and its rules admit `mac` of it and `check_wrapped` for the token block alone.
2. Run every instance of the ring with `EntriesUnproven`. `Options.Entries` (`--entries`) has no default, and the token program takes `--wraps` when it hosts the seal block.
3. Move the seal block to `WrapsProven`.
4. Wait, and reconcile the ring once.
5. Switch to `EntriesProven`.

[The move](../blocks/token/docs/token-block.md#the-proof-of-an-entry) says how long to wait and what to do when the seal block keeps no data key yet.

## `largefile/postgres`

For the step to 0.41.0 or later:

1. Make sure that no long transaction is open on the table `files`.
2. Start the new version, which runs `Migrate`, or run `Script` with your own tool.
3. Do not restart a program of the older version: it goes on while it runs, and does not start again.

[The database](../largefile/postgres/README.md#the-database) says which role may migrate and how to go back by hand.

## The rule from now on

Every release adds its row to the table above. A security repair is a version of its own.
