# Upgrading: what each release asks of you

Find the version you run and the version you want, and go through every row between them, the row of the new version included, from the oldest to the newest. "May be skipped" says whether you can go past a release without installing it, but what its row asks of you still has to be done. Under "Stored data", "not changed" means that what atoom stored before keeps its form, so an older version can still read it.

The full list of changes is in the [changelog](../CHANGELOG.md). The table starts at v0.24.0.

## The releases

| Version | Stored data | You must do something | May be skipped | Security repair |
| --- | --- | --- | --- | --- |
| 0.43.2, 0.43.1 | Not changed. | Nothing. | Yes | No |
| 0.43.0 | Not changed. | `key/service`: if your code looks for the reason `store` when a call runs out of time, look for `slow`. `policy` on AWS Lambda: [call `ReloadIfDue`](../policy/docs/policy-loader.md) (Rust: `reload_if_due`) at the start of each invocation. | Yes | No |
| 0.42.0 | Not changed. | Security repair, please update. `blocks/seal`: [update every instance that shares a store](#blocksseal) in one go, then rotate once. Which generation seals has changed too. | Yes | Yes |
| 0.41.0 | Changed: [the tables of `largefile/postgres`](#largefilepostgres). A version before 0.41.0 does not start on them. Large files sent in pieces are new; reading them with an older version was not tried. | `largefile/postgres`: run migration 2. `largefile/s3`: uploads in pieces are on by default and [need more rights and a lifecycle rule](../largefile/s3/README.md#in-pieces), or set `"pieces": false`. Your own key driver, if you run the key kit on it: give it the root `conformance-root-data`. | Yes | No |
| 0.40.1 | Not changed. | Security repair, please update. `blocks/seal`: update every instance that shares a store. | Yes | Yes |
| 0.40.0, 0.39.0 | Not changed. | Nothing. | Yes | No |
| 0.38.0 | Changed when you make the move of [`blocks/seal`](#blocksseal). A version before 0.38.0 does not open what is sealed after it. | Security repair, please update. `blocks/seal` and `blocks/token`: the update alone does not switch the repair on; [make the move of the seal block](#blocksseal), and with a ring [that of the token block](#blockstoken). `Options.Wraps`, and with a ring `Options.Entries`, are now required. `convert/office`: `memory_bytes` is at least 128 MiB. Go host that links `expvar`: register `"/"` on the default mux before `harden.Process`. | Yes | Yes |
| 0.37.0 | Not changed. | Nothing. | Yes | No |
| 0.36.0 | Not changed. | `convert/scan-openai`: if you look for `text_cut` to find a missing part, look for `text_unread` too. With a server that cannot answer in pieces, set [`--keep-loops`](../convert/scan-openai/README.md#a-model-that-repeats-itself). | Yes | No |
| 0.35.0 | Not changed. | `policy` in Go: a policy with several networks in one `isInRange` is now refused; rewrite it. `policy` in Rust: `Fault::rule` is now a `Cow<str>`. | Yes | No |
| 0.34.0 | Not changed. | Nothing. | Yes | No |
| 0.33.0 | Not changed. | [PIN release](decisions/0080-the-pin-release-is-a-contract-of-its-own.md) (`key/yubikeypiv`, `key/yubikey`): update carriers and drivers together, because the old calls are gone; the reason `key_plan` is now `peer_keys`. A host of `key/yubikeypiv` that sets `PeerKeys` also sets `Options.Allow` and calls `Host.ServeRelease`. Hosts of `describe`, `convert` and `transcribe`: `engine` and `killed` mean new things; see [the changelog](../CHANGELOG.md#v0330---2026-12-27). | Yes | No |
| 0.32.0 | Not changed. | Nothing. If you start to call `Draw` of `convert/pdf`, [give its container more memory](../convert/pdf/README.md#memory-of-the-container). | Yes | No |
| 0.31.0 | Not changed. | AWS drivers: the six executables are gone; [move to `atoom-aws`](../CHANGELOG.md#v0310---2026-12-26). `convert`: voice has left the port; remove the fields for it if your code names them. | Yes | No |
| 0.30.0, 0.29.0 | Not changed. | Nothing. | Yes | No |
| 0.28.0 | Not changed. | `blocks/state` with your own rules hook: a rule that allows every write now allows `Restore`, a rule that allows every read now allows `Export`, and a rule for `ListTenants` by the empty tenant must name `EVERY_TENANT`. If you implement the store or state service yourself, add `Restore` and `Export`. | Yes | No |
| 0.27.1 | Not changed. | If you build a server from the generated code yourself: add `codec.HandlerOptions()...` (Go) or `atoom_socket::NoEcho` (Rust). A driver of your own that repeats an unreadable request value in its error now [fails its conformance kit](../CHANGELOG.md#v0271---2026-12-25). | Yes | No |
| 0.27.0 | Not changed. | Images: pull `ghcr.io/opwerm/atoom-<id>`; those of 0.26.0 and before stay under `ghcr.io/truvity/`. Check an attestation with `--repo opwerm/atoom`. `blocks/state` with your own rules hook: a rule that allows every verb that does not write now allows `ListTenants`. | Yes | No |
| 0.26.0 | Not changed. | Nothing. | Yes | No |
| 0.25.0 | Not changed. | `key/awskms`: a KMS access denial is now `permission_denied`, reason `denied`, not `internal`, reason `store`. `blocks/seal` in its own process: run it and the token server on this release. | Yes | No |
| 0.24.0 | Not changed. | Go: replace `github.com/truvity/atoom/` with `atoom.id/` and run `go mod tidy`; in the same step, update every library you use that itself uses atoom. Rust: take the crates from `https://atoom.id/git`. See [Upgrade (breaking)](../CHANGELOG.md#upgrade-breaking). | Yes | No |

## `blocks/seal`

From a version before 0.38.0, in this order:

1. Update every instance that shares a store, in one go, with `Options.Wraps` set to `WrapsFirstForm`. Until all are updated, change no list and no least generation, and rotate only on an updated instance. Then rotate once.
2. Change all instances to `WrapsProven` together, with a short stop.
3. Seal again the values that live long.

With a token ring, follow the order under [`blocks/token`](#blockstoken). Read [Moving to proven wraps](../blocks/seal/docs/seal-block.md#moving-to-proven-wraps) before step 2: keyed hashes change, and old values need `OpenFirstFormUntil` to open.

If you run 0.38.0 or later and go to 0.42.0 or later, only step 1 applies, and you keep the form of wraps you already use. Read [which generation is the current one](../blocks/seal/docs/seal-block.md#which-generation-is-the-current-one): `MinGeneration` no longer makes a key by itself, so `Seal` and `Mac` can wait for a `Rotate`. A host that offers no `Rotate` should offer it to its operator.

Data keys under the root (from 0.41.0) are a choice, not an upgrade step. What was sealed under wrapped keys no longer opens after [that change](../blocks/seal/docs/seal-block.md#moving-to-data-keys-under-the-root).

## `blocks/token`

For a ring that has no proofs yet (a version before 0.38.0):

1. Update the seal block that serves the ring.
2. Run every instance of the ring with `EntriesUnproven`.
3. Move the seal block to `WrapsProven`.
4. Wait, and reconcile the ring once.
5. Switch to `EntriesProven`.

[The move](../blocks/token/docs/token-block.md#the-proof-of-an-entry) says how long to wait, what the seal host's rules must allow and what to do when the seal block keeps no data key yet.

## `largefile/postgres`

For the step to 0.41.0 or later:

1. Make sure that no long transaction is open on the table `files`.
2. Start the new version, which runs `Migrate`, or run `Script` with your own tool.
3. Do not restart a program of the older version: it goes on while it runs, and does not start again.

[The database](../largefile/postgres/README.md#the-database) says which role may migrate and how to go back by hand.

## The rule from now on

Every release adds its row to the table above. A security repair is a version of its own.
