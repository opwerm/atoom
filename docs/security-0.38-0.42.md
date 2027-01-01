# The security repairs of 0.38.0, 0.40.1 and 0.42.0

## In short

Somebody who could **write the store** of `blocks/seal` or `blocks/token`, with no access to any private key, could make the block use a key of their own. 0.38.0 repairs this, **but only after you make the move**. 0.40.1 and 0.42.0 repair how the seal block chooses among its own keys when items are removed, damaged or at unusual numbers.

## Who is touched

| Go module (its path before 0.24.0) | Who | Versions |
| --- | --- | --- |
| `atoom.id/blocks/seal` (`github.com/truvity/atoom/blocks/seal`) | hosts with data keys (seal or MAC purposes): planted keys | 0.4.0 to 0.23.0 under the old path, 0.24.0 to 0.37.0; later while on `WrapsFirstForm` |
| `atoom.id/blocks/token` (`github.com/truvity/atoom/blocks/token`) | hosts of a ring: planted keys | 0.8.0 to 0.23.0 under the old path, 0.24.0 to 0.37.0; later while on `EntriesUnproven` |
| the seal block, either path | hosts with data keys: the choice of the generation | 0.4.0 to 0.41.0 |

Signing with a key of the key store was not affected, nor was a token block without a ring. `key/pair` is not part of this; where you must know who sealed, use its [proven form](../key/pair/docs/proven.md).

## What could happen

**Planted keys, up to 0.37.0. Repaired in 0.38.0:** a wrap proves its maker and a ring entry carries a proof ([record 0096](decisions/0096-what-the-store-holds-is-data-never-a-proof.md)). Before, a writer of the store could:

- make the block seal new values under the writer's key, and so read them, if they could also see them;
- make values that the block opened as genuine;
- know the key of your new keyed hashes, and so compute them;
- create a key for a scope that your rules never let anybody create;
- add a public key to a token ring, so that tokens signed with its private key verified.

The writer could not read older values or private keys.

**Going back, up to 0.40.0. Repaired in 0.40.1 for a running instance; 0.42.0 made the rule stricter.** By removing or damaging items, a writer could make an instance seal under an older generation again, and nothing said that it had gone back. A rotation could give a number a second key, so values under the first no longer opened. Now a running instance does not seal under an older generation than one it has used, and its rotations give no such number a second key. An instance that is started again knows only what the store holds, so there both can still happen. A least generation in the configuration (`ScopeMinGeneration`) prevents going back below it.

**Stopped lines, up to 0.41.0. Repaired in 0.42.0 for lines that have a usable key.** One item at a very high number could stop sealing and leave no number for a rotation. A holder of a listed wrapping key, for example a stolen machine, could do the same. Now, on such a line, a generation counts only when it is at most 1024 above the ones below it ([record 0100](decisions/0100-which-generation-of-a-data-key-is-current.md)). A scope that has no usable key yet can still be stopped by one such item. The way out is a least generation for that scope, and then `Rotate`.

## What to do

1. **First, keep a copy of the store's items and access log.** A ring removes entries that it does not believe when its item gets large, and normal work changes the item too.
2. **Look for signs:** writes to the block's items by anybody but the service, generations that your facts and logs do not know, kids in a ring that your key store or minter never made, revocations that are missing. Before 0.38.0 the blocks did not report planted items. After the move, `wrap.untrusted` and `ring.untrusted_key` report an item without a valid proof when the block reads it for its own use. They do not show every change of the store, and no report does not mean that nothing was planted before. If you find something, suspect everything sealed, opened, hashed or accepted since then. A value that opens under a planted key may be the writer's text. Name an unknown kid in `Options.Revoked`.
3. **Update to the newest version;** 0.42.0 is the first that holds all three repairs. [Upgrading](upgrading.md) says what each release on the way asks of you. Until every instance on a store is updated, change no list of recipients and no least generation, and rotate only on an updated instance. When all are updated, rotate once. `Seal` and `Mac` can now be refused (`unavailable`, reason `rotate`) until somebody calls `Rotate`: when a least generation is above the current one, also for a new scope, or when the newest generation that a running instance has used is gone. So give your operator a way to call `Rotate`. Setting a least generation no longer makes a key. Your own key driver must accept its own public key in `Ecdh`: run the key kit. See [what changed](../blocks/seal/docs/seal-block.md#which-generation-is-the-current-one).
4. **Make the move.** The update alone does not switch the first repair on; `Options.Wraps` and `Options.Entries` have no default. The order differs: without a ring follow [the seal block](../blocks/seal/docs/seal-block.md#moving-to-proven-wraps), with a ring [the token block](../blocks/token/docs/token-block.md#the-proof-of-an-entry). Keyed hashes change. While the block uses proven wraps and `OpenFirstFormUntil` is not set, values sealed before the switch do not open. Seal those you need again before the date you set.
5. **Narrow who can write the store.**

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
