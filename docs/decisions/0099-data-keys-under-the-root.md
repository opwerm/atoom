# 0099. Data keys under the root, with rights that cannot make a signing pair

Status: accepted, 2026-12-30 (the owner's decision). Built, in the next release ([Built](#built)). It says how the second item format of [0048](0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md) is made in the [`seal`](../../blocks/seal/README.md) block, and settles most of what 0048 left open for it.

## Context

A host of the `seal` and `token` blocks needs two keys today: a root, which seals its daily signing pairs, and a wrapping key (`ECDH-P384`), which seals its data keys. The second one shuts out every key store without key agreement: OpenBao ([0094](0094-a-key-driver-over-openbao-transit.md)), and a key service that offers only `Seal` and `Open` ([0083](0083-the-root-of-an-installation-without-a-cloud-key-service.md)).

[0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md) splits the rights on the root: the minter makes pairs, the server only opens. A server that makes data keys under the root needs a right to make something. It must not be the right to make a signing pair.

## Decision

1. **A host chooses where its data keys lie:** `DataKeysWrapped`, as today and the default, or `DataKeysUnderRoot`: one blob under the root for each scope, purpose and generation. Under the root the block declares no wrapping key and never asks for key agreement. A host with both needs one root and nothing else.
2. **The context of a data key has the domain `seal`.** A signing pair keeps `token`. The installation, the scope (`-` for the installation's own), the purpose and the generation follow as in 0048.
3. **A new operation, `data_key`,** in the declaration of a root. It allows `GenerateDataKey` and nothing else. `encrypt` allows what it did. The server has `decrypt` on the root of the pairs, and `data_key` and `decrypt` on the root of the data keys. The two may be one key.
4. **Nothing of the old kind is read under the root.** The keys under the root have their own place in the store and their own generations. What was sealed under wrapped keys no longer opens, and keyed hashes have new values. Moving is a stop, a setting and a start.
5. **No proof of the maker is added.** Only who holds a right on the root can make a blob that opens in its context.

## What each role needs

| Key store | Server | Minter |
| --- | --- | --- |
| AWS KMS | `Decrypt` where the domain is `token` or `seal`; `GenerateDataKey` where it is `seal` | `GenerateDataKeyPairWithoutPlaintext` where it is `token` |
| OpenBao | `datakey/plaintext` and `decrypt` | `encrypt` |
| A key service | seal and open for the purpose of the data keys; open for the purpose of the pairs | seal for the purpose of the pairs |

On KMS both also have the conditions of 0048 on the installation and on exactly five context keys.

## Consequences

- Every root driver is enough for a whole host.
- The server can make random data keys, and cannot seal a key that it chose. So it cannot make a signing pair.
- **An OpenBao policy does not see the context.** There a minter that was broken into could write a data key that it knows. Two Transit keys prevent that.
- **Who can write the store and kept a copy of its items** can delete the newest generation, and can put back an erased item or a marked key; the host is not told. After a mark, a host sets `MinGeneration` above it, so that the block does not seal below that generation. An erasure that must hold against such a writer rests on the store's own rights and backups.
- **A lost root loses everything that was sealed under it.** So this is for data that can be thrown away, such as the sessions of a sign-in service: people sign in again. **A host whose data must outlive the root, such as an archive, does not choose it** unless the root itself can be restored from a backup. Recovery recipients ([0059](0059-a-data-key-under-a-root-may-also-be-wrapped-for-a-recovery-recipient.md)) are not built with this; the stored item leaves room for them.
- Calls to the key store: two for each new generation (make it, then open the new blob once before it is stored), and one for each key, instance and time in the cache.

## Built

Where the code says more than the decision:

- **The names.** `Options.DataKeys` with `DataKeysWrapped` (the zero value) and `DataKeysUnderRoot`; `Options.DataRootPurpose` (`data-root` when empty) and `Options.DataRootKeyID`; `KeyPurposesUnderRoot` for the declaration of the driver. The stored item is `atoom.seal.v1alpha1.RootDataKey`, a `form` and the `blob`, at `<prefix>rootkey/<scope>/<purpose>/<generation>`. The data root has a purpose name of its own in the port, so that the two roots can be two keys; a driver may name one key for both.
- **The block refuses either of its two roots when the port serves it with `encrypt`**, and every option that belongs to wraps. It does not call the data root when it starts: a new instance with the root away starts, and its first call that needs a key fails with `unavailable` (`root`).
- **The current generation is the highest that opens.** A higher one that the root answers `blob` for is passed over, at most 32, and the block reports it, rate-limited; when nothing of the line opens the call is refused (`failed_precondition`, `blob`) and no key is made beside the old ones. `Rotate` makes the first free number above the highest that opens, passing over taken and marked numbers. A generation that the caller names is never passed over, and neither is one whose root is away or refuses the call.
- **A new blob is opened once** before it is stored, and must answer the key it was made with.
- **A root that refuses the block** is `unavailable` (`denied`), so that a caller asks again after the sign-in or the policy is put right; no answer within the block's own time limit is `unavailable` (`root`).
- **Bytes that the root did not open** are not sent to it again for `CacheTTL`, at most one minute, or until `Forget`; a current generation reached by passing over is remembered no longer than that.
- **`Rewrap` is refused** (`failed_precondition`, `under_root`): there are no wraps to rewrite. Instances learn of an erased scope when `CacheTTL` ends, or by `Forget`. `SignWrapped`, `CheckWrapped` and `RevokeWrapped` work as before.
- **`Erase` deletes the keys of both kinds** in both modes, and counts both.
- **In the drivers** `encrypt` still allows `GenerateDataKey`. In the OpenBao driver only two `ROOT` purposes may name one Transit key.

## Roads not taken

| Road | Why not |
| --- | --- |
| Give the server `encrypt` | It could then seal a signing pair of its own under the context of the ring |
| Open old data for a time beside the new | It needs the wrapping key in the process for that time, and rules for two kinds of generation. No host asks for it |
| Number the new generations after the old ones | The two kinds have their own places and need no common numbering |
| Move the data keys under the root without opening the data again | The pass must hold both keys, and every host so far can throw its sealed data away once |
