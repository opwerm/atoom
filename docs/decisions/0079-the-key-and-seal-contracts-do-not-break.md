# 0079. The key and seal contracts do not break

Status: accepted, 2026-12-27 (the owner's decision). Nothing of it is built. It partly supersedes [0015](0015-versioning-and-consumption.md): the sentence "`v1alpha1` may break until it becomes `v1beta1`" no longer holds for the contracts named here. It starts with the release that carries [0080](0080-the-pin-release-is-a-contract-of-its-own.md). [0096](0096-what-the-store-holds-is-data-never-a-proof.md) closes a fault of security under section 4, and writes its new stored form at the host's word in place of one release later.

## Context

A consumer pins one exact version of atoom, so until now a break reached nobody unannounced ([0015](0015-versioning-and-consumption.md)). That works while the two sides of a contract come from one build.

It stops working when a product serves an atoom contract to **other** products. A key service that offers `atoom.key.v1alpha1` and `atoom.seal.v1alpha1` to its clients has clients with other pins, updated on other days. And what the seal block writes, sealed values and wrapped data keys, outlives every version that wrote it.

One part is held already: CI runs `buf breaking` at the level `FILE` against the last release ([proto-breaking.sh](../../tools/scripts/proto-breaking.sh)). It sees fields and calls. It does not see that a refusal got another word, that a call became stricter, or that a stored value no longer opens.

## Decision

### 1. The core

**The core is two packages, each as a whole: `atoom.key.v1alpha1` and `atoom.seal.v1alpha1`,** with `atoom.common.v1alpha1`, whose `Refusal` both use. `store`, `source`, `blob` and `transport` can follow, each by a record of its own, when a product serves it to others or asks. Every other contract stays as 0015 has it.

The core stays small on purpose. Each break of a core contract costs a second package that is served and tested beside the old one.

### 2. What is promised

| Part | Promise |
| --- | --- |
| **The wire** | No call, message, field or enum value is removed, renamed or renumbered, and none changes its type. New ones may come. |
| **Behaviour** | A request that was served is served, with the same meaning. A case of the kit is not removed or turned round. A driver may still offer fewer calls than another; which ones it offers is in `Capabilities` and on its page. |
| **Keyed hashes** | `Mac` gives the same octets for the same key, label and input. Callers keep the result and compare it later, or use it as a name. |
| **Refusals** | A cause keeps its code and its reason word. A new word may come for a new cause. A caller that does not know a word acts on the code. Two words come from in front of the contract and are held too: `caller` from the [socket guard](../../docs/socket-guard.md) and `token` from the network listener. |
| **Stored and signed forms** | What a released version wrote, every later version reads: the envelope, the wraps in the store, the blobs of the root layer, the labels of recipients and the `key_id`. The names inside a key derivation and inside bound data (the domains, the installation, the layout of an address) are part of the form. **There is no end date:** writing an old form may stop, reading it may not. |
| **The texts of the PIN release** | They are not stored, so they have an end. When a text or its seal gets a new form, a driver accepts the old one for as long as an old package is served (section 4), and then refuses it: a form accepted for ever would be a way back to a weak one. Its calls are not in the core (0080). |

**A new stored form is written one release after the first that reads it,** and only when the host turns it on. So instances of two neighbouring releases can work on one store during an update.

### 3. What is not promised

- The Go and Rust libraries: names of functions, options and types. The minor version rises for a break there, as today.
- The settings of a program, log lines, texts for people, timing and memory.
- The calls an administrator makes on the seal block (`Rotate`, `Rewrap`, `Erase`, `RevokeWrapped`, `MarkCompromised`): their wire is held, but what they do in detail may change with a minor release.
- A call that a page marks as "on trial". The mark is set when the call is added, never later.

### 4. When a break is needed

- **A break is a new package,** beside the old one. Both are served, over the same keys and the same store, and the kit runs on both.
- **The old package is served for at least six months** after the first release that has the new one, and until the consumers that the README lists have moved. A number of releases says nothing here: atoom has made several in one week. The changelog names the release that the time counts from and the first possible day.
- **A fault of security is closed at once,** also when that refuses what was served before. The changelog and the page of the contract say what changed. A stored form is not dropped even then: a weak one is read, no longer written, and a page says how to seal again.

### 5. How it is held

| Part | Held by | Today |
| --- | --- | --- |
| The wire | `proto-breaking`, plus a list of the core's packages. A package of the list cannot be named in `proto-removed.txt` | the check runs, the list is to be made |
| Refusals | a table of cause, code and word for each contract, read by the kit; a change of a line fails until the line of the released table is kept | the words are on the pages; the kit tests many of them, not all |
| Stored forms, keyed hashes | test vectors with fixed bytes, kept for each released form and never edited | exist for the envelope and the wraps; to be made for `Mac` and for the blobs of the software driver's root |
| Behaviour | the kit of the last release, run against the new drivers | to be made |

The last line is the strongest check: a kit that a client could have written against the last release still passes. It costs one more run of two kits.

### 6. The name stays

The packages keep the name `v1alpha1`. It says less than the rule, so the page of each core contract, the README and the changelog say "does not break, record 0079" where they say "a field may change" today.

## Consequences

- A product can serve the key and seal contracts to clients with other pins.
- A mistake in a core contract stays for at least half a year. So what does not belong there leaves before the promise starts: that is 0080.
- One maintainer has to keep old packages alive. This is why the core is two contracts and not seven.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| No promise before 1.0 | full freedom | a product that serves the contracts would have to make the promise itself, for code it does not own |
| Rename to `v1beta1` now | the name says what holds | every consumer changes imports and vendored files, and nothing works better; the wire name of `Refusal` would change with it |
| Promise all contracts | one simple sentence | most have one user or none and will change; the promise would be broken or would stop them |
| Two release lines, core and rest | a quiet number for the core | two numbers and a table of combinations. To be looked at again when a consumer is hurt by it |
| Only the wire | cheap, the check exists | clients act on reason words, and stored values have no wire check |

## Open

- Whether six months is right. A consumer that updates its machines one at a time asked for it.
- Whether the four calls of the root layer are core from the start. This record says yes, because the package is promised as a whole.
