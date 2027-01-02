# The security repairs of 0.38.0, 0.40.1, 0.42.0 and 0.46.0

## In short

Somebody who could **write the store** of `blocks/seal` or `blocks/token`, with no access to any private key, could make the block use a key of their own. 0.38.0 repairs this, **but only after you make the move**. 0.40.1 and 0.42.0 repair how the seal block chooses among its own keys when items are removed, damaged or at unusual numbers. 0.46.0 repairs two cases in which the seal block itself **could destroy a key that was still good**, and answered success.

## Who is touched

| Go module (its path before 0.24.0) | Who | Versions |
| --- | --- | --- |
| `atoom.id/blocks/seal` (`github.com/truvity/atoom/blocks/seal`) | hosts with data keys (seal or MAC purposes): planted keys | 0.4.0 to 0.23.0 under the old path, 0.24.0 to 0.37.0; later while on `WrapsFirstForm` |
| `atoom.id/blocks/token` (`github.com/truvity/atoom/blocks/token`) | hosts of a ring: planted keys | 0.8.0 to 0.23.0 under the old path, 0.24.0 to 0.37.0; later while on `EntriesUnproven` |
| the seal block, either path | hosts with data keys: the choice of the generation | 0.4.0 to 0.41.0 |
| `atoom.id/blocks/seal` | hosts with proven wraps where one instance is the only recipient (also a host that gives no list), and a purpose sets `CallerGeneration`; of a ring, only while an instance ran with `EntriesUnproven`: a key written over | 0.38.0 to 0.45.0 |
| the seal block, either path | hosts that run `Rewrap` with `remove_unlisted` while wraps of the first form are in the store: a last good wrap removed | 0.17.0 to 0.45.0 |

Signing with a key of the key store was not affected, nor was a token block without a ring. `key/pair` is not part of this; where you must know who sealed, use its [proven form](../key/pair/docs/proven.md).

## What could happen

**Planted keys, up to 0.37.0. Repaired in 0.38.0:** a wrap proves its maker and a ring entry carries a proof ([record 0096](decisions/0096-what-the-store-holds-is-data-never-a-proof.md)). Before, a writer of the store could:

- make the block seal new values under the writer's key, and so read them, if they could also see them;
- make values that the block opened as genuine;
- know the key of your new keyed hashes, and so compute them;
- create a key for a scope that your rules never let anybody create;
- add a public key to a token ring, so that tokens signed with its private key verified.

The writer could not read older values or private keys.

**Going back, up to 0.41.0. Repaired in 0.42.0 for a running instance, in part in 0.40.1.** By removing or damaging items, a writer could make an instance seal under an older generation again. Before 0.40.1 nothing said that it had gone back, and a rotation could give a number a second key, so values under the first no longer opened. 0.40.1 tells it (`generation.warning`, reason `lower`) and gives no number that the instance remembers using a second key, but it could still seal under the older generation. From 0.42.0 a running instance refuses to seal (`unavailable`, reason `rotate`) rather than go below a generation it has used. An instance that is started again knows only what the store holds, so there both can still happen. A least generation in the configuration (`ScopeMinGeneration`) prevents going back below it.

**Stopped lines, up to 0.41.0. Repaired in 0.42.0 for lines that have a usable key.** One item at a very high number could stop sealing and leave no number for a rotation. A holder of a listed wrapping key, for example a stolen machine, could do the same. Now, on such a line, a generation counts only when it is at most 1024 above the ones below it ([record 0100](decisions/0100-which-generation-of-a-data-key-is-current.md)). A scope that has no usable key yet can still be stopped by one such item. The way out is a least generation for that scope, and then `Rotate`.

**A key written over, 0.38.0 to 0.45.0. Repaired in 0.46.0:** where the caller names the generation, a `Mac` that met a proven wrap it did not trust wrote a new key over it and answered with a hash under that key. It did so only on an instance that was the only recipient, when the rules let the call make a key and the call did not set `existing`. A damaged or copied item was enough, and so was a wrong setting, such as a changed installation name or a former maker that was not listed. Nobody learned a key. But the old key was lost, and the hashes of that generation no longer matched the earlier ones. The signs were the fact `wrap.untrusted` and then `data_key.make` for the same purpose, scope and generation. Now the call is refused (`unavailable`, reason `wrap`; at the token block, reason `seal`) and the item stays, unless the purpose sets `ReplaceUntrusted`.

A ring that ran with `EntriesUnproven` could lose the key of its proofs in this way, and with it every proof of that ring, those of the revocations too. Such a run puts new proofs on the revocations and on the keys it can vouch for; an entry that no instance can vouch for is not believed after the switch to `EntriesProven`. An instance that ran with `EntriesProven` beside it could miss a revocation for up to 15 minutes. With `EntriesProven`, a ring in use never had its key written over.

**A last good wrap removed, 0.17.0 to 0.45.0. Repaired in 0.46.0:** `Rewrap` with `remove_unlisted` did not check that this instance could open its own wrap of a key when that wrap was of the first form. The wrap could be damaged or copied from elsewhere, or the installation name or the wrap domain could have been changed. The pass then still removed the wraps of the recipients that were no longer listed, and answered success. Where no listed recipient could open the key, what was sealed under it was lost. For proven wraps the pass always looked first. Now it does so for both forms: it leaves such a key alone, tells `wrap.untrusted`, and answers `unavailable`, reason `wrap`, after the other keys are done.

## What to do

1. **First, keep a copy of the store's items and access log.** A ring removes entries that it does not believe when its item gets large, and normal work changes the item too.
2. **Look for signs:** writes to the block's items by anybody but the service, generations that your facts and logs do not know, kids in a ring that your key store or minter never made, revocations that are missing. Before 0.38.0 the blocks did not report planted items. After the move, `wrap.untrusted` and `ring.untrusted_key` report an item without a valid proof when the block reads it for its own use. They do not show every change of the store, and no report does not mean that nothing was planted before. If you find something, suspect everything sealed, opened, hashed or accepted since then. A value that opens under a planted key may be the writer's text. After the update, name an unknown kid in `Options.Revoked` (new in 0.38.0).
3. **Update to the newest version;** 0.46.0 is the first that holds all of these repairs. An instance of an earlier version can still write over a key or remove a last good wrap, so update every instance that shares a store, and until then run no `Rewrap` with `remove_unlisted`. [Upgrading](upgrading.md) says what each release on the way asks of you. From a version before 0.38.0, update with `WrapsFirstForm`, and a ring with `EntriesUnproven`. Until every instance on a store is updated, change no list of recipients and no least generation, and rotate only on an updated instance. When all are updated, rotate each seal purpose once, but not a MAC purpose whose hashes you keep: [a rotation changes them](../blocks/seal/docs/seal-block.md#a-rotation-changes-keyed-hashes). `Seal` and `Mac` can now be refused (`unavailable`, reason `rotate`): when a least generation is above the current one, also for a new scope, or when the newest generation that a running instance has used is gone. In the second case, first look for the missing items in a copy of the store. Otherwise call `Rotate` on the instance that refuses, not on another one, which could make the missing number again with another key. So give your operator a way to call `Rotate`. Setting a least generation no longer makes a key. Your own key driver must accept its own public key in `Ecdh`: run the key kit. See [what changed](../blocks/seal/docs/seal-block.md#which-generation-is-the-current-one).
4. **Make the move.** The update alone does not switch the first repair on; `Options.Wraps` and `Options.Entries` have no default. The move protects only when the list of recipients does not come unchecked from the same store ([proven wraps](../blocks/seal/docs/seal-block.md#proven-wraps)), and, with a ring, when your rules let only the token block call `mac` for `ring-entry`. The order differs: without a ring follow [the seal block](../blocks/seal/docs/seal-block.md#moving-to-proven-wraps), with a ring [the token block](../blocks/token/docs/token-block.md#the-proof-of-an-entry). Keyed hashes change. While the block uses proven wraps and `OpenFirstFormUntil` is not set, values sealed before the switch do not open. Seal those you need again before the date you set.
5. **Narrow who can write the store.**
6. **Look back, for the two cases of 0.46.0.** Start from the facts that your host kept.
   - *A key written over:* only purposes with `CallerGeneration` are touched (`ring-entry` of a token ring is one), and only after the move to proven wraps. Among the facts made after that move, look for `data_key.make` a second time for the same purpose, scope and generation, with no `wrap.erase` between, often just after `wrap.untrusted`. The move itself makes each key once more under a number that was there before: that is not a sign. Without such facts, hash again a value whose hash you kept, with the same purpose, scope, label and generation, and set `existing`, so that the call makes no key. Take only hashes made after the move: older ones always differ. If the two differ, the key is another one. First put a wrong setting right. Then put back, from a copy of the store from before, the one item of that wrap, and call `Forget` or restart the instance. Do not put back the whole store: that also brings back old rings without their later revocations, old seal counters and missing marks. Hashes made since then under the new key no longer match.
   - *A last good wrap removed:* `wrap.remove` names each key that lost a wrap. For each such key of the first form, open one value sealed under it, where the block still opens the first form (`WrapsFirstForm`, or before `OpenFirstFormUntil`). For a MAC purpose, hash a value whose hash you kept, with `existing`, on an instance that runs `WrapsFirstForm`. If no listed instance opens it, look for the removed wrap in a copy of the store; the recipient that it was made for can still open it.

## What stays possible

This is what stays **after the move**. Without it, planted keys still work, also in the newest version. A writer of the store can still, among other things:

- remove or damage items, so that what depends on them is lost or the service stops;
- put back items that were genuine once;
- remove a compromised mark and the generations above it, so that an instance that is started again seals under the compromised one (a least generation above it prevents this);
- remove a seal counter, so that a generation seals more than its limit;
- plant marks or counters that rotate early or stop seals;
- remove the newest generation, so that an instance that has not used it since its start makes that number again at its next rotation, with another key;
- until `OpenFirstFormUntil`, make values that `Open` accepts.

A writer can remove a revocation from a ring; kids in `Options.Revoked` stay refused. Somebody who can write the store and holds a listed wrapping key, a former maker's too, can still make keys that the others accept. More about this: [the seal block](../blocks/seal/docs/seal-block.md#what-a-writer-of-the-store-can-still-do), [the token block](../blocks/token/docs/token-block.md#the-proof-of-an-entry), [data keys under the root](../blocks/seal/docs/seal-block.md#data-keys-under-the-root).
