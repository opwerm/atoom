# 0065. Reading a whole store and restoring it: a list of tenants, `Export` and `Restore`

Status: accepted, 2026-12-24 (owner decision). It extends [0028](0028-the-state-block-and-its-registry-of-kinds.md) (a verb of the block) and [0036](0036-store-port-parity-with-sluis-v1.md) (a call of the store port), and refines [0042](0042-the-lease-form-of-a-temp-kind.md) (a lease across a restore) and [0043](0043-a-scoped-handler-of-the-item-port.md) (the scoped handler, `Restore` and `Export`). `ListTenants`, `Restore` and `Export` are built.

## Context

Two uses need the same two operations:

- **A backup.** A consumer reads its store, encrypts what it read and keeps it. Later it writes it back.
- **A move.** An installation goes from one engine to another, for example from rqlite to PostgreSQL.

An engine's own copy does neither well. It goes back into the same engine only, and it takes the change log and its epoch with it (see [Traps](#traps-for-a-consumer)).

At the port, `Query` with an empty prefix and `linearizable: true` reads every live item, page by page, with its version, value, expiry, index entries and counter. At the `state` block, `List` gives the same for one tenant and one kind. What was missing:

1. **The tenants.** `List` of a kind of a tenant takes one tenant, and no call named them.
2. **One point in time.** Each page is a read of its own.
3. **The way back.** `Transact` sets the version itself, so no call could write an item at the version it had.
4. **The `logged` mark.** The engines keep, for each item, whether it was written with a log row, because its expiry must then be logged as a delete. No read shows it. An item restored without it would expire without a word to its watchers.

The archive format, its encryption and the job stay with the consumer. atoom gets no backup block now ([0008](0008-blocks.md): a block needs a second consumer).

In this record **a tenant** is the second part of an address. The scope is the instance's own name, and a caller never names it.

## Decision

### 1. The list of tenants

`StateService.ListTenants` names the tenants that hold items of a kind, as [record 0064](0064-the-tenants-of-a-kind.md) says. It changes no driver and nothing in the store port. With `List` at `LINEARIZABLE` it gives a consumer a whole read, each item read at its own moment.

It says no more than the caller's listings do: for a caller kept to its own ids, and for every caller of a self-scoped kind, both show the caller's own ids only. So **a backup job must not run as a caller kept to its own ids**, and **a self-scoped kind cannot be backed up through the block by another caller**: it is read at the port.

### 2. `Export`, a stream

`ItemService.Export` streams the items under one or more prefixes, or the whole store, with the `logged` mark of each, as `Restore` takes them ([store port](../../store/docs/store-port.md#export)).

- **A server stream, not pages.** A snapshot lives in one transaction or one copy. The stream is a `start`, batches that are one `Restore` request each, and an `end`.
- **It names its guarantee.** `SNAPSHOT`: every item as it was at one moment. `INTERVAL`: every item right by itself, all read between two times that the answer names; items written in one transaction can be torn. The caller names the least it accepts, and a driver that cannot give it refuses and sends nothing. `Capabilities.export` says which a driver gives.
- **A stream without its end message is not an export**, however it stopped. The `end` holds the number of items and a SHA-256 of them, over a form that the proto comment defines field by field, so that any language can compute it.
- **No switch in a driver.** Whoever can call `Export` there can read the same items with `Query`.
- **One at a time where it costs the store something.** `store/rqlite` (space) and `store/postgres` (vacuum, a connection) refuse a second as busy, and end one that runs past a maximum (an hour unless the host says otherwise).
- **The scoped handler refuses `Export` until the host turns it on for that scope** (`scoped.AllowExport()`), and then narrows it to the scope. The tenant reads nothing more than with `Query`, but an export takes a place that the whole store may have one of: a slow tenant could hold it and block the backups of the others.
- **The block has a verb `export`** of its own, which names kinds of one storage class, with no list of tenants. The rules hook gets the tenant `*` for a kind that has tenants, and for `ListTenants` too ([0064](0064-the-tenants-of-a-kind.md)): the empty tenant also means the items with none. It does not write. A caller that the rules allow its own ids only is refused, and a self-scoped kind is exported whole. Config and secret kinds are refused.
- **The block exports ended leases** that the store still holds, with an empty value and the lease's end as the expiry, which is what `Restore` takes. A move by `Export` and `Restore` keeps fencing tokens growing.
- Expired items and the idempotency keys of the counters are left out. No value is opened: a plain value, a key and an index entry leave in the clear, so the archive must be encrypted.

| Driver | Guarantee | How |
| --- | --- | --- |
| `store/memory` | `SNAPSHOT` | a copy of the items under the one lock |
| `store/postgres` | `SNAPSHOT` | one `REPEATABLE READ, READ ONLY` transaction for the whole stream ([documentation](https://www.postgresql.org/docs/current/transaction-iso.html)) |
| `store/rqlite` | `SNAPSHOT` | one write copies the items and their index entries into two tables; the batches come from the copy, which is then dropped |
| `store/dynamodb` | `INTERVAL` only | pages of a strongly consistent `Query`; no read of a whole table is one point in time ([transactions](https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/transaction-apis.html)) |

Measured on 2026-12-24 on rqlite 10.6.6, one node, 40,100 items of 400 bytes, before the driver was written: pages of 500 were torn in 10 reads of 10; one statement for all rows was never torn and took the engine's memory from 57 to 634 MiB; a copy made by one write, then pages from it, was never torn, took 0.8 s (the copy 0.07 s) and 76 MiB.

When no one writes, every driver gives one point in time. A move stops the writers anyway.

### 3. `Restore` at the port

`ItemService.Restore` writes items at the versions they had ([store port](../../store/docs/store-port.md#restore)). A `StoredItem` is a `DriverItem` and the mark `logged`.

- **Only where nothing is.** A key that the engine still holds, live or expired, is never written. So no call lowers a version, and `Restore` cannot change an item that is there.
- **Only the driver sets a version, in every other call.** `Put` has no field for it.
- **Off until the host turns it on:** `Options.AllowRestore`, `with_allow_restore(true)`, `--allow-restore`, `allowRestore`. `Capabilities.restore` is true only then; otherwise the call is `unimplemented`. A driver that does not serve `Capabilities` offers no `Restore`.
- **The request is checked whole first**, and a bad item refuses it with nothing written: at most 100 items, each key once, and a version of 1 to 2^62. **A version above 2^62 is refused**, so that a restored item can still change.
- **One outcome for each item, in order:** `RESTORED`; `SAME`, the engine holds exactly this item; `TAKEN`, it holds something else, which is left as it is; `EXPIRED`, the expiry has passed and nothing is written.
- **A `TAKEN` is a finding.** Someone wrote to the target. The consumer keeps ordinary writers out until the restore is complete; if it does not, a second run brings back an item that was deleted in between.
- **The change log is the target's.** Epoch and sequences are not copied, so every saved resume point is refused and its watcher lists again. A `logged` item leaves a put row in the transaction that writes it.
- **The idempotency keys are gone**, as after a put ([0044](0044-an-idempotency-key-on-add-and-count.md)).

How the drivers write:

| Driver | The write |
| --- | --- |
| `store/memory` | inserts under the lock, where the map has no row |
| `store/postgres` | one transaction for the call, under the advisory locks of all its keys |
| `store/rqlite` | one transaction for the call |
| `store/dynamodb` | **the items one after another**, each with its index entries in one write, on the condition that the key is not in the table |

**A broken call on DynamoDB has restored the items before the point where it broke**, and answers with an error and no outcomes. The same request again answers `SAME` for those, unless someone has written there or the item has expired meanwhile.

An item can fit one engine and not another. `store/dynamodb` takes **at most 99 index entries, 380 KiB of value and 400 KiB for the whole item, and no `logged` item** (it keeps no change log); `store/dynamodb` and `store/postgres` also bound the name and the value of an index entry. Such an item refuses the whole request. A move is tried on an empty target before the day it counts.

The scoped handler ([0043](0043-a-scoped-handler-of-the-item-port.md)) refuses `Restore` unless the host turns it on for that scope (`scoped.AllowRestore()`): a tenant that can name versions could bring back its old ones.

### 4. `Restore` in the `state` block

`StateService.Restore` takes 1 to 64 items of one storage class ([state block](../../blocks/state/docs/state-block.md#restore)).

- **A verb of its own, `restore`.** The rules hook is asked for each item, with the request's `authorization`. It is a verb that writes, so a host that allows a caller every write allows it too and must refuse it by name.
- **The self-scoped flag does not narrow it**, so that such a kind can come back. `Allow::OwnIds` does.
- **The registry's rules hold.** A config or secret kind is refused; its source holds it. The indexes must be declared, a sealed value must have the form of an envelope, and the host's values hook is asked. The block sets `logged` from the kind's `watchable`.
- **The expiry is taken as it is**, also past the kind's longest TTL. **A temp item with no expiry is refused**: it would stay for ever.
- **A lease comes back ended**, at its version, kept for a full `lease_hold` from the restore, whatever its value and expiry were. Nobody holds a lease after a restore, and the next holder gets a higher token. For a lease the answers mean: `RESTORED`, it was written, ended; `SAME`, the store holds an ended lease at this version, whenever it ended or was restored; `TAKEN`, the store holds anything else there, such as a lease that someone has taken since. A lease is never `EXPIRED`. The block's clock judges whether the lease found has ended, so a replica whose clock is behind can answer `TAKEN` for a lease that was restored correctly: the call is repeated once the clocks agree.
- **A request the driver cannot read for its size** is `invalid_argument`/`batch` at `items`: the block's request to the driver is larger than the caller's, and the caller sends fewer items.
- **The typed clients have no `Restore`.** They show neither an item's index entries nor its bytes; the job uses the generated client.
- **The block reads the driver's `Capabilities` when it starts.** A switch that is turned on or off on the driver reaches the block at its next start.

The block does not reach items of a kind that no declaration names any more, nor items that other code keeps in the same store: the wraps of the `seal` block and the rings of the `token` block. A consumer reads and restores those at the port.

## Traps for a consumer

- **Versions repeat after a backup is restored.** The backup holds version 7, the lost system had gone on to 9, and the restored one gives 8 and 9 again, to other content.
  - **ETags.** A client that holds "8" is told "not modified" for bytes it never saw, or its `If-Match: 8` overwrites them. The consumer's ETag holds a mark of its own that changes at each restore from a backup.
  - **Fencing tokens.** A resource outside the store has seen token 9. It refuses the new holder's 8, or takes a late write of the old holder. Before the store opens again, the consumer makes sure that no old holder runs, and restores the lease items at a version above every token it may have given. A sealed value does not bind the version, so a margin breaks no seal.
  - **A lease the archive does not know** starts at token 1. It was first taken after the backup, or the archive was made with `List`, which skips a lease that has ended (`Export` carries it while the store keeps it). If the names are known, the consumer restores an ended item above every token for every name. If they are not, the store opens only when `lease_hold` has passed since the lost system gave its last lease.
  - **A move repeats no version of the items it carries** if the writers stop before the reading. **A move by the block's `List` does not carry ended leases**, released ones included, so their tokens start at 1 again. **A move by `Export` carries them**, as long as the store still holds them (`lease_hold` after their end), and so does a second move, since what `Restore` wrote is exported again.
- **The reading order: values, then key wraps, then what was taken away** (erasures, revocations, marks of compromised keys). A wrap read before the values misses the key of a value sealed in between. The restore goes the other way, and the store opens last.
- **An archive undoes an erasure.** Erasures and revocations after the backup are not in it. The consumer keeps a list of them elsewhere and applies it before the store opens.
- **The seal counters go back.** The consumer rotates its data keys after a restore from a backup.
- **An engine's own copy brings the epoch along.** After a load of an rqlite backup, a `pg_restore` or a point-in-time recovery, the log gives the same sequences to other changes, and a watcher that saved a later point goes on without a word once the log has passed it. The host draws a new epoch before it opens such a store.
- **An expiry is a moment, not a length.** Sessions of an archive from last week are all expired.
- **An `Export` of two storage classes is two exports**, each a snapshot of its own moment.
- **The tenants first, then a `List` for each, has a hole:** a tenant made after the first step is missing. Reading the tenants again at the end finds it.

## Consequences

- A consumer can back up and move a store without knowing its engine, except for the limits above.
- `Restore` is a strong right: whoever has it can name versions. It has its own switch, its own verb and no default.
- A backup of a running system is one point in time for one storage class of one store, on every engine but DynamoDB.
- The conformance kits hold every driver to `Restore` and `Export` and move a set of items between each ordered pair of engines that the run starts, reading with `Export`. The item kit writes while an export is read and holds a `SNAPSHOT` driver to one point in time.
- A Go type that implements a service handler without the generated `Unimplemented...Handler`, and a Rust type that implements a generated service trait, gain a method to write.

## What is not proven

- Everything about real DynamoDB: DynamoDB Local shows neither its speed nor its cost nor how often a read is torn.
- The speed of a restore on any driver.
- For `Export`: the rqlite copy on a cluster of three nodes, on small boards, with a large store or a change of leader; how long any driver takes and how much memory it uses with a large store; what a long export costs a busy PostgreSQL; real DynamoDB. The kits use one node of each engine, at most 20,000 items or 10 MiB, and do not measure memory.

## Roads not taken

| Road | Why not |
| --- | --- |
| A backup block | one consumer; the format, the keys and the schedule are its own |
| A `version` field on `Put` | every ordinary writer could set a version, and the rule that conditions rest on would be gone |
| `Restore` always on | every holder of a store's socket could name versions |
| `Export` always on in the scoped handler | one tenant could keep the backups of all the others waiting |
| `Restore` over an item that is there | a restore would become a way to lower a version |
| `Restore` refusing temp kinds | a move would sign everybody out, and fencing tokens would start at 1 |
| Keeping a self-scoped kind to the caller's own ids on `Restore` | no backup of such a kind could come back |
| `ListTenants` as a call of the port too | four drivers would change to save round trips |
| Pages with a snapshot handle | a driver would keep a transaction or a copy between calls and guess when the caller has gone |
| A driver that silently gives less than a snapshot | a consumer would learn at the restore that its backup is torn |
| Copying the log, the sequences and the epoch | a saved point would be good in two stores that then part |
| Carrying the idempotency keys | four private forms in one contract, for a promise that lasts minutes |
| Raising every version at a restore by a fixed step | it hides the ETag trap and does not close it: no step is surely larger than what was lost |
| The change log as the backup | not every write is logged, the log is trimmed, and `store/dynamodb` keeps none |
