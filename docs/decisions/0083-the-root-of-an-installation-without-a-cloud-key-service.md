# 0083. The root of an installation without a cloud key service

Status: accepted, 2026-12-27 (the owner's decision). Way A is built ([`key/service`](../../key/service/README.md)). It adds to the section "Where each root runs" of [0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md), and changes one rule of [the architecture](../architecture.md) (section 3).

## Context

A program that signs with daily pairs needs a **root**: the key that seals those pairs ([0048](0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md), [0050](0050-working-keys-are-wrapped-and-the-token-blocks-ring-mints-its-own-generations.md)). There are four root drivers on paper, and this is what a self-hosted installation can use today:

| Root of 0048 | State |
| --- | --- |
| (a) AWS KMS | built; needs AWS |
| (b) software, the "lab root" | built; development and lab hosts only |
| (c) software, sealed to a card | not built |
| (d) the card itself | built for data keys; it does not seal signing pairs |

So **self-hosted, one of the three shapes atoom is made for, has no root for production.** 0049 allows a software root there only when its key set is sealed to hardware, and nothing can do that yet.

## Decision

### 1. The normal root is a sealed one

A self-hosted installation whose signatures or sealed data anybody relies on uses a root that does not lie readable on a disk or in a cluster's store of secrets. There are two ways, for two kinds of home:

| Way | For | The root is |
| --- | --- | --- |
| **A. a root driver over `Seal` and `Open`** (section 3) | an installation with a key service | a data key of the service. It never comes to the program's machine |
| **B. the software root, its key set sealed** and opened once at the start | one machine with a card or a TPM, and no key service | in the memory of the driver, and sealed on the disk |

**B needs one addition to `key/software`:** taking the opened octets from its host, where today it reads files only. How they were sealed is then the host's: a card, a TPM (systemd can do that for a service), or a key service. The same addition serves a wrapping key that a key service locks ([0082](0082-encryption-that-a-host-does-not-notice.md), section 1).

### 2. The software root in the open: a named exception, not a second normal way

An unsealed software root may serve something real for a time when **all** of this is true, and the owner of the installation has said yes to it in writing:

1. **Nobody grants a right because of a signature made under it.** No application reads the signed identity to decide who may do what.
2. **What it protects is small:** read-only pages, a few people, nothing used to repair the installation itself.
3. **Everything it opens can be thrown away and made again,** and lives a short time. The store is in no backup.
4. **It adds little to what is already in reach.** Whoever can read the root's file can already read the program's other software keys in the same place. That place is encrypted at rest, and only administrators of the installation read it.
5. **Root and store lie apart,** so one leaked copy is not both.
6. **The rules of 0049 for the process hold:** the driver is a process of its own, hardened, and the minter and the server have one each, `encrypt` only and `decrypt` only.
7. **A start stops when a key is missing or is not the expected one.** The root is never made by itself, but the software driver does make a missing **signing or wrapping** key. So the host checks the files, and the public keys against its settings, before the driver starts.
8. **It has an end:** a latest date, and the sealed root that is to replace it.
   - **Before the exception begins,** two things are tried on a test host: changing the root as in section 4, with a second software root in place of the first, and the way back to what was there before the program: the software keys deleted, and the program's client removed at the issuer. So the exception can end on its date with nothing new.
   - **Before the latest date,** the change to the sealed root is tried there.
   - **On that date,** without a sealed root in service, the way back is taken. The date is moved only by a new yes of the owner.

When one of these stops being true, for instance the first application that reads the identity, the exception ends first.

**Anchor keys need the same yes.** 0049 asks for a KMS key or a card for every anchor purpose on a production host. A program whose sign-in key is registered by hand at an issuer has such a key, and as a software file it is a second exception. It is worth more to a thief than the root: with it he can present himself to the issuer as the program, until the registration is changed. So the exception names it and says who takes it out of the issuer, and how: a removal that was prepared and tried in advance, and that the owner can apply alone. A time is promised only where somebody is on watch.

**This part of the exception ends** on the date of condition 8, or earlier: on the day the issuer reads the program's public keys from an address of the program. The key is then a working key of 0049 under the sealed root, and it rotates. No card is needed for it. A program whose address the issuer cannot reach keeps the anchor key, and with it the date.

**Is a software root with conditions enough for a home as the normal way? No.** The conditions are about what is behind the root, and that grows with every application. A sealed root has no such list to keep true.

### 3. Way A: a root driver over `Seal` and `Open`

**Yes, it belongs in atoom.** It serves the key port and is held to the key port's kit, and any host of a seal block can be behind it.

| Call of the root layer | What the driver does |
| --- | --- |
| `Encrypt` | `Seal`, bound to the five fields of the context as the address |
| `Decrypt` | `Open` with the same address; an envelope that does not open is `blob`, as with the other roots |
| `GenerateDataKey`, `GenerateDataKeyPairWithoutPlaintext` | made in the driver, then `Seal` |

- **No contract changes.** The blob is an envelope of the seal block, 34 octets longer than what is in it.
- **The service enforces who may do what:** the minter's identity may only `Seal`, the server's only `Open`. That is the split of 0049, and it no longer hangs on a declaration beside the program.
- **The service away:** running programs go on with the pairs they hold, for 15 minutes by default. After that, and for a new copy of the program, signing stops until it is back. A longer time is the host's choice, at most an hour.
- **The driver sees each pair in its memory** for a moment, so it hardens itself. This is weaker than KMS, where the private key is made inside the service.
- **The key service itself, and whatever repairs it, must never need this root.** Else each waits for the other.
- **Size:** small. The KMS root is about 170 lines beside its shared parts, and the software one 170 with 320 for its file. This driver has no file, but it has a client, settings, a page, and a start. The cases of the root in the key port's kit exist and are used as they are.

**One rule of the repository stands in the way:** a driver may not require a block, and the contract of `Seal` and `Open` belongs to a block. Three ways out:

| Way | Pro | Contra |
| --- | --- | --- |
| **a named exception: this driver may require the generated client of the seal contract, never the block's code** (chosen) | one line in the check, no code moves | the first exception |
| move the seal contract into a module of its own | clean | every user of the contract changes an import, and [0079](0079-the-key-and-seal-contracts-do-not-break.md) promises they do not have to |
| the driver outside atoom | no rule is touched | each host of a seal block writes its own, and none is held to the kit |

### 4. Changing the root later

**No pair is moved.** The driver behind the socket is changed, the rings are revoked, and the minter makes new pairs under the new root. What was signed before is refused after that, or the old public keys stay published for the life of the last token, when the old root was not leaked.

This is only for signing pairs. A host that also has **data keys** under a root cannot throw them away. It writes new generations under the new root and keeps the old root until the last value under it is gone. So a host that starts with the exception of section 2 puts no data keys under that root. The per-recipient wraps of [0040](0040-one-wrap-method-for-the-seal-block.md) are the better form there: they move with `Rewrap`.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| Drop the rule of 0049 and let the software root run anywhere | nothing to build | a copy of one file forges every signature, and nobody sees the copy |
| No root: one software signing key that never changes | simpler for one program | no rotation, and a second way of signing to keep for ever |
| A driver for the secret store of the cluster (its own encryption service) | the root stays in that store | a driver for one product, and way A does the same for any seal block |
| Seal the pairs to the card of each machine | no root | one wrap for each machine and each day, and the block has no such form |

## Open

- The order is settled: the addition for B comes first, because it is small and 0082 wants it as well. The driver of way A comes after it.
- Whether the driver says in `Capabilities` that its root is sealed, so that a host can require it (0049 asks for this and leaves the form open).
- How long a pair may stay in memory when the service is away, against how fast a revoked one must go.
