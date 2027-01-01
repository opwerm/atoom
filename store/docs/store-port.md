# The store port

`atoom.store.v1alpha1.ItemService`: a store of **items**. An item is a key, a version, bytes, an optional expiry and the index entries its writer computed. A driver sees items and nothing else; it never knows what the bytes mean. The contract is [item.proto](../proto/atoom/store/v1alpha1/item.proto); this page is its rules in prose, and the conformance kit ([README](../conformance/README.md), [the suite](../conformance/docs/suite.md)) holds every driver to them.

The port has eight calls:

| Call | What it does |
| --- | --- |
| `Capabilities` | what the driver offers: the optional calls it declares |
| `Get` | an item by key; `not_found` (reason `absent`) if absent or expired |
| `Query` | items by key prefix, or by index entry, in key order, paged |
| `Transact` | conditions, puts and deletes, all or none |
| `TailLog` | the change log from a sequence, as a stream; optional (see Capabilities) |
| `Add` | adds to the counter of a key in one conditional write, up to a ceiling, once for an idempotency key; optional (see Capabilities and [Counters](#counters)) |
| `Restore` | writes items at the versions they had, each only where the driver holds nothing; optional, and off until the host turns it on (see Capabilities and [Restore](#restore)) |
| `Export` | streams the items under some prefixes, or the whole store, at the guarantee the driver declares (see [Export](#export)) |

## The contract

- **A key** is printable ASCII without a space, at most 512 bytes. Anything else is `invalid_argument` with the reason `address`.
- **A version** is set by the driver: 1 when an item is created, plus 1 at each change. Only [`Restore`](#restore) names the version of an item that it makes, and the next change adds one to it. An item that is removed and made again starts at 1 again; the driver keeps no counter for a key that is gone. A consumer that needs a version that only grows (a fencing token) keeps one item that it never deletes and gives it no expiry, and changes it by conditional update. The state block's lease form ([record 0042](../../docs/decisions/0042-the-lease-form-of-a-temp-kind.md)) gives a temp kind the same guarantee without that item, by keeping the expired item for a hold the declaration names.
- **`Transact`** applies conditions, then deletes, then puts, and all or none. A condition expects `absent: true` or a version; a condition that expects neither is `invalid_argument` with the reason `batch`. A failed condition aborts the call with `aborted`, the reason `version` and the field path `conditions[i]` for the first that failed. A key may be written or deleted once per request. A put with no condition writes the next version.
- **One put with one condition is one conditional update**, not a transaction. A counter that many callers change depends on it, and a driver must not turn it into something slower.
- **An index** is a set of `(name, value)` entries that the writer computes and sends with the put. `Query` by `index` and `index_value` lists the items that have the entry, in key order, under the key prefix. The driver never computes an index.
- **`Query`** pages by key. A `page_size` of 0 is 100, above 500 is 500. A `page_token` is empty for the first page, or any valid key under the prefix: the page begins with the next greater key that the question matches. The key of the token need not exist, and the token need not come from an answer, so a caller can start a listing after a key it names, or go on after an item that is gone. `next_page_token` is the last key of the page, as bytes, and is empty on the last page. `linearizable: true` asks for a read that sees every write acknowledged before it; a driver that cannot give one refuses the call (`unavailable`) and never answers a weaker read in its place. `Get` has the same flag.

## Capabilities

`Capabilities` is the first call a caller makes and the one the kit makes. It says:

- `store`: the name of the engine (`memory`, `rqlite`, `dynamodb`, `postgres`);
- `tail_log`: whether the driver keeps the change log;
- `counter`: whether the driver serves `Add`, each add as one conditional write ([Counters](#counters));
- `counter_idempotent`: whether the driver serves the idempotency key of `Add` ([record 0044](../../docs/decisions/0044-an-idempotency-key-on-add-and-count.md); [Counters](#counters)). It is true only where `counter` is;
- `counter_idempotent_keys`: the number N of the newest idempotency keys of an item that the driver keeps for sure (1 to 4096; 128 by default, 16 for `store/dynamodb`), set when `counter_idempotent` is true. The driver keeps no more than 2N, forgets the oldest, and never refuses an add for the number of keys it holds ([Counters](#counters)).
- `restore`: whether the driver serves `Restore`. It is false unless the host turned the call on ([Restore](#restore));
- `export`: the guarantee `Export` gives, `SNAPSHOT` or `INTERVAL`; unset for a driver that serves no `Export` ([Export](#export)).
- `durability` ([records 0012](../../docs/decisions/0012-store-durability.md) and [0017](../../docs/decisions/0017-the-memory-store-is-lossy.md)): what an acknowledged write survives. `DURABILITY_STRICT`: it survives a crash and a failover. `DURABILITY_LOSSY`: a failover or a restart can lose it. Unset (`DURABILITY_UNSPECIFIED`): the driver declares none, which is a driver from before the field. `store/dynamodb`, `store/postgres` and `store/rqlite` declare `strict`, `store/memory` declares `lossy`. A consumer refuses a binding that is weaker than its data needs, and one that declares nothing where its data needs a durability.

The kit holds a driver to a value of the record, and the conformance run of this repository to the value in the table of drivers below; it cannot crash an engine behind a socket, so a driver's own test does (the rqlite driver kills `rqlited` and finds every acknowledged write after the restart, with the kit's `durability_before_crash` and `durability_after_restart`).

A call the driver does not offer answers `unimplemented`, and the driver says so here. The kit skips the cases that need it and runs a case of its own that holds the driver to its word.

A driver with `tail_log: false`:

- answers `TailLog` with `unimplemented`;
- refuses a put or a delete that asks for a log row (`log: true`) with `unimplemented`, reason `log`, field `puts[i].log` or `deletes[i].log`, and writes nothing, so that no change is lost silently;
- names no log head and no epoch in `QueryResponse` (both 0).

A driver with `counter: false` answers `Add` with `unimplemented` and writes nothing. It never serves the call by a read and then a compare-and-set in its place: a caller that needs a counter refuses such a binding, it does not get a slower one.

A driver with `counter_idempotent: false` answers an `Add` that names an idempotency key with `unimplemented` and the reason `idempotency_key`, and writes nothing; it never adds without the key's protection. A caller that sends keys must not send one to a driver that has not declared it: a driver from before the field would ignore it and count a repeat twice.

A driver with `restore: false` answers `Restore` with `unimplemented` and the reason `restore`, whatever the request holds, and writes nothing.

A driver that does not serve `Capabilities` (it answers `unimplemented`) is taken to offer every call but `Restore` and `Export`, which are younger. Drivers may also be stricter than the contract in the size of a `Transact` (`store/dynamodb` takes 100 writes, not 256) and say so in their documentation.

A Go host that binds a store driver by name has the start hold it to these answers: the registry of [`driver`](../../driver/README.md) calls `Capabilities` after it opens the driver and refuses the start when the host's `driver.Require` (a `Durability` of `strict` or `lossy`, `TailLog`, `Counter`) asks for more than the driver declared ([record 0037](../../docs/decisions/0037-driver-selection-and-registration.md)).

## Time to live

- **An item past its `expires_at` is absent** to a read, a listing and a condition, whatever the engine still holds. A put over it, not yet freed by a sweep, continues from its version, so a version never goes back.
- **A sweeper frees the space** of expired items (rqlite's leader runs one, postgres and memory run one on a timer; DynamoDB does it with its time to live). The sweep only frees space; correctness comes from the read-time check. An item with no expiry is never swept.
- **The consumer sets every timestamp**, never the engine. A driver's clock only compares with `expires_at` and picks what to sweep. This matters for a replicated engine: a replica that computed its own `now` would disagree with the others.

## Counters

`Add(key, delta, ceiling, expires_at)` serves a counter that many callers change at once, such as the counter of a limit check ([record 0028](../../docs/decisions/0028-the-state-block-and-its-registry-of-kinds.md), "Counters for the limit check"): one call per check, with the sum and the comparison made by the driver, because a read followed by a compare-and-set is too slow on a hot item (27 to 88 a second on three-node rqlite, against an aim of about 100).

- **The counter is a signed 64-bit integer the driver keeps beside the item's value**, under the same key. The driver keeps a number and never knows what it counts. `DriverItem.counter` shows it on `Get` and `Query`.
- **One conditional write.** The driver adds `delta` to the counter only if the sum is at most `ceiling`, in one write of the engine (an `UPDATE ... WHERE`, DynamoDB's `UpdateItem` with a condition), and answers the counter after the add and the item's version. A sum that would pass the ceiling is refused with `resource_exhausted` and the reason `ceiling`, and nothing is written. Concurrent adds never pass the ceiling and never lose a unit.
- **`delta` is 1 or more and `ceiling` 0 or more**; anything else is `invalid_argument` with the reason `counter` and the field path `delta` or `ceiling`. A counter only grows: there is no refund, and a caller that needs no ceiling passes the largest value. A call that names itself with an idempotency key is added once ([below](#the-idempotency-key)).
- **An add to a live item changes the counter and the version**, and keeps the value, the index entries and the expiry. The version grows by one, as at any change.
- **An absent or expired item starts from 0**: the add makes an item with an empty value, no index entry, `delta` in its counter and `expires_at` as its expiry (none when unset). Over an expired item not yet freed by a sweep the version continues, as for a put (see [Time to live](#time-to-live)).
- **`expires_at` is read only when the add makes the item.** A later add keeps the expiry the item has, whatever it passes, so an add stays one write of the counter and the version (a driver that keeps the expiry beside each index entry, as `store/dynamodb` does, would otherwise rewrite them). A counter of a period gives every add the end of the period; a caller that must change the expiry puts the item again, which starts the counter at 0.
- **A put replaces the item, its counter included**: after a put the counter is 0, and the idempotency keys the item held are forgotten.
- **An add writes no change-log row.** A watcher does not see a counter change; a reader reads the counter when it needs it.
- **Durability is the driver's**: an acknowledged add survives what an acknowledged put survives (`durability`). The kit's `durability_before_crash` and `durability_after_restart` hold a driver's crash test to its counter too.

The exact shape was chosen in the pull request of the port call, to be settled against sluis's first caller of the limit check (record 0028).

### The idempotency key

`AddRequest.idempotency_key` names an add ([record 0044](../../docs/decisions/0044-an-idempotency-key-on-add-and-count.md)), so that a caller that did not see the answer can send it again and not count twice.

- **The key** is empty (none), or 1 to 64 bytes of printable ASCII without a space; anything else is `invalid_argument` with the reason `idempotency_key` and the field path `idempotency_key`. It holds no identifier of a person: it is stored in the clear.
- **The scope is the item**: the same key on another item is another add.
- **A repeat** (a call whose key the item holds) writes nothing and answers the counter and the version of the first answer, with `replayed: true`. The driver does not compare the `delta`, `ceiling` and `expires_at` of a repeat with the first call's: the key names the operation. A repeat is judged after the arguments are checked and before the ceiling, so a counter at its ceiling still answers the repeat of the add that took it there.
- **A refusal is not remembered.** A call refused at the ceiling wrote nothing; a repeat is judged again, and stays refused while the counter and the ceiling are as they were.
- **Retention: the newest N keys.** A key is kept no longer than the counter it was added to: not past the counter's `expires_at`, and not past the item's put, delete, sweep or making again. Within that life a driver keeps the newest N keys of an item and forgets the oldest; N is `Capabilities.counter_idempotent_keys` (128 by default, 16 for `store/dynamodb`). It keeps at least N and never more than 2N, so a key is forgotten for certain once 2N newer keys have been recorded. **An add is never refused because the item holds many keys.** A repeat of a key that was forgotten adds again: a counter is approximate, and a repeat is answered for the retries of one operation, which come soon.
- **One write.** The look for the key, the ceiling, the add and the record of the key are one conditional write. Callers that send one key at once add once, and each is answered the same.

## Restore

`Restore(items)` writes items at the versions they had: into a store that was lost, from a backup, or into another engine, for a move. It is the design of [record 0065](../../docs/decisions/0065-reading-a-whole-store-and-restoring-it.md). A `StoredItem` is a `DriverItem`, as `Get` and `Query` show it, and the mark `logged`.

- **Only where nothing is.** A key that the engine still holds, live or expired, is never written. So a restore changes no item that is there and lowers no version. No other call names a version: `Put` has no field for it.
- **Off until the host turns it on**: `Options.AllowRestore` (Go), `with_allow_restore(true)` (Rust), `--allow-restore` on a thin main, `allowRestore` in the entry of a Go driver. Whoever can call it chooses versions, so a host turns it on for the restore and off again. `Capabilities.restore` says which it is.
- **The whole request is checked first**, and a bad item refuses it with nothing written: at most 100 items (`batch` at `items`), each key once (`batch`), a good key (`address`), a version of 1 to 2^62 (`version`), a counter that is not negative (`counter`), and index entries that have a name (`index`). The field paths begin with `items[i].item`. An empty request has an empty answer.
- **Then one outcome for each item, in the order of the request:**

| Outcome | When |
| --- | --- |
| `RESTORED` | the key was free: the item is written with its version, expiry, index entries, counter and `logged` mark |
| `SAME` | the engine holds exactly this item: an earlier call wrote it |
| `TAKEN` | the engine holds something else at the key, which is left as it is |
| `EXPIRED` | the item's expiry has passed: nothing is written, whatever the engine holds |

- **Each item is all or none; the call is not.** A call that ended `unavailable` may have written some of its items. Send the same request again: what was written answers `SAME`. The comparison is of the whole item: the version, the value, the expiry in milliseconds, the index entries as a set, the counter and the mark.
- **A `TAKEN` is a finding.** It means that someone wrote to the target. Keep ordinary writers out until the restore is complete: if a user deletes an item between two runs, the second run brings it back.
- **The change log is the target's.** Its epoch and sequences are not copied, so a watcher with a saved position lists again. An item with `logged` leaves a put row in the transaction that writes it, so a watcher that already follows the target misses nothing, and its removal is logged later. A driver that keeps no change log refuses such an item (`unimplemented`, reason `log`, at `items[i].logged`): send it without the mark.
- **No read shows the mark.** The writer knows which of its items it writes with a log row. The state block takes it from the kind.
- **The idempotency keys are not restored**, as after a put: an `Add` that is repeated across a restore adds again.
- **An item can fit one engine and not another.** `store/dynamodb` takes 380 KiB of value and at most 99 index entries, and `store/postgres` bounds the name and the value of an index entry. Such an item refuses the request with its field path. Try a move on an empty target before the day it counts.
- **Mind the size of a message.** The sockets of this repository read a message of 4 MiB at most, so a caller with large values sends fewer items in a call.

The traps of a restore for a consumer (versions that repeat after a backup, ETags, fencing tokens, the order of reading and writing) are on the page of the [state block](../../blocks/state/docs/state-block.md#restore). One trap is of the port:

- **An engine's own copy brings the epoch along.** After a load of an rqlite backup, a `pg_restore` or a recovery to a point in time, the log has its old epoch and gives the same sequences to other changes. A watcher that saved a later position goes on without a word once the log has passed it. A store that is filled with `Restore` has a log and an epoch of its own, and does not have this trap.

## Export

`Export(prefixes, at_least)` streams the items under some prefixes, or the whole store, as `Restore` takes them: for a backup, or for a move. It is the design of [record 0065](../../docs/decisions/0065-reading-a-whole-store-and-restoring-it.md). `Query` cannot do this: each of its pages is a read of its own, so items written in one transaction can be read apart.

- **The stream** is a `start` (the guarantee given and the time the reading began), any number of `batch`, and an `end` (the time it ended, the number of items, and a SHA-256 of what was sent). **A stream without its `end` is not an export**, however it stopped. A caller counts and hashes what it received and takes the export only when both agree. The bytes that are hashed are in the comment of `ExportEnd.sha256` in [item.proto](../proto/atoom/store/v1alpha1/item.proto); [`atoom_store_export::Check`](../export/README.md) (Rust) and `atoom.id/store/export.Read` (Go) do the whole check. Both refuse an item with a field they do not know (`Broken::Unknown`, `ErrUnknown`): the digest does not cover it, so the export cannot be checked. The JSON form drops such a field while it is read, so check over the protobuf form.
- **The guarantee.** `SNAPSHOT`: every item as it was at one moment. `INTERVAL`: every item right by itself, all read between the two times, so items written in one transaction can be torn. `at_least` is the least the caller accepts, and unset means `SNAPSHOT`: a driver that cannot give it refuses (`failed_precondition`/`guarantee`) before anything is sent. When nobody writes, both are one point in time, and a move stops its writers anyway.
- **The items.** Every live item once, in the order of the keys as bytes, each with its version, value, expiry, index entries, counter and the mark `logged`. An item past its expiry is left out, and so are the idempotency keys of the counters. A batch is one `Restore` request at most (100 items, about 1 MiB, or one larger item), and it goes into `Restore` as it came.
- **Prefixes.** At most 64, each a good key. A prefix inside another adds nothing. No prefix is the whole store.
- **A slow or gone caller.** The driver reads about as fast as the caller does and holds a few batches in memory at most. A caller that drops the stream frees what the export held.
- **The caller's deadline covers the whole stream**, not only the first message: when it passes, the export ends without its `end`, and it is not an export. A caller that reads a large store sets a deadline that fits it. **A Rust host that calls from inside a handler passes the handler's deadline on, 30 seconds by default** ([the call context](../../docs/call-context.md#the-deadline)); a backup starts a call of its own, in a task of its own, so that neither the handler's deadline nor its end cuts it: `tokio::spawn(call::scope(Call::new().with_timeout(Duration::from_secs(3600)), backup()))`. The same holds for an export of the [state block](../../blocks/state/docs/state-block.md#export): a caller of the block that names no deadline gets the block server's default, and the block passes what is left to the driver.
- **A driver has no switch.** Whoever can call `Export` there can read the same items with `Query`. The [scoped handler](#a-scoped-handler) has one, off by default. Nothing is opened: plain values, keys and index entries leave in the clear, so an archive must be encrypted.

| Driver | Guarantee | How | What it costs |
| --- | --- | --- | --- |
| `store/memory` | `SNAPSHOT` | a copy of the items under the one lock, then the stream from the copy | the memory of what is exported, once more; writers wait for the copy |
| `store/rqlite` | `SNAPSHOT` | one write copies the items and their index entries into two tables; the batches are read from the copy, which is then dropped | the space of what is exported, once more on every node; one export of a namespace at a time |
| `store/postgres` | `SNAPSHOT` | one `REPEATABLE READ, READ ONLY` transaction on a connection of its own | vacuum keeps old row versions while it is open; one export at a time for each process |
| `store/dynamodb` | `INTERVAL` | pages of a strongly consistent `Query` | the reads |

A driver that runs as many exports as it takes answers `resource_exhausted`/`busy`, and the caller asks again later. `store/rqlite` and `store/postgres` end an export that runs longer than their maximum (`--export-max-duration`, an hour by default) with `deadline_exceeded`/`duration`. [rqlite](../rqlite/docs/design.md) and [PostgreSQL](../postgres/docs/design.md) say more.

## The change log

- **A put or a delete with `log: true` writes a change-log row in the same transaction.** No change that asked for a row is missed, and none is invented. A row holds the key, the version after the change and whether it was a delete; it holds no value, so a watcher reads the value when the row is delivered. A delete's row holds the version the item had when it was removed, and the delete of an absent key logs nothing.
- **Expiry is a delete** to a watcher: the sweeper that frees an item written with a log row writes its delete row.
- **`QueryResponse.log_head`** is the newest sequence, read before the page, so a `TailLog` from it misses nothing the page shows. It is never 0: a log starts with a marker row at sequence 1.
- **`TailLog` from 0** starts after the newest row at the time of the call. A sequence beyond the newest, or below the oldest the log keeps, is `failed_precondition` with the reason `sequence_expired`: a watcher must not resume where a change could be lost.
- **The log has an epoch**, `QueryResponse.log_epoch`: a nonzero value the driver draws at random when it creates the log and keeps with the log. A log that is made again (a restore into a new database, a reset) begins its sequence again, so a saved sequence would name another position; the epoch tells them apart. A `TailLog` from a nonzero sequence is good only under the epoch that came with it: any other, an absent one included, is `sequence_expired`, and a stream ends with the same refusal if the log's epoch changes under it. A driver that cannot read an epoch refuses the call (`unavailable`) and never names a position without one.
- **The log is kept for a bounded window** (the driver sets it; the rqlite, postgres and memory drivers: one hour by default, at most seven days) and the sweeper trims it. A trim raises a floor, and a tail behind the floor is `sequence_expired`.

## Refusals

Every refusal is a Connect error with the `Refusal` detail of [common](../../common/docs/refusal.md): a reason from a closed list and the path of the field at fault, never a value.

| Code | Reason | When |
| --- | --- | --- |
| `not_found` | `absent` | `Get` of a key that is absent or expired |
| `invalid_argument` | `address` | a bad key, or a page token that is not a key under the prefix (`page_token`) |
| `invalid_argument` | `batch` | a bad `Transact` (a condition that expects nothing, a key written or deleted twice, more than 256 operations), a `Restore` of more than 100 items or with a key twice, an `Export` of more than 64 prefixes |
| `invalid_argument` | `argument` | a `page_size` below 0 (`page_size`) |
| `invalid_argument` | `index` | an `index_value` with no `index`, or an index entry of a put or of a restored item with no name |
| `aborted` | `version` | a failed condition, with `conditions[i]` |
| `invalid_argument` | `version` | a `Restore` of an item with version 0 or above 2^62 (`items[i].item.version`) |
| `failed_precondition` | `sequence_expired` | a sequence or an epoch the log does not hold (`from_sequence`) |
| `unimplemented` | `log` | a put, a delete or a restored item asks for a log row of a driver that keeps no change log (`puts[i].log`, `deletes[i].log`, `items[i].logged`) |
| `unimplemented` | `restore` | `Restore` on a driver whose host did not turn it on (`restore: false`) |
| `unimplemented` | `export` | `Export` through a [scoped handler](#a-scoped-handler) whose host did not turn it on |
| `invalid_argument` | `guarantee` | an `Export` that asks for a guarantee the contract does not name (`at_least`) |
| `failed_precondition` | `guarantee` | an `Export` that asks for a snapshot of a driver that gives an interval (`at_least`) |
| `resource_exhausted` | `busy` | an `Export` while the driver runs as many as it takes |
| `deadline_exceeded` | `duration` | an `Export` that ran past the driver's maximum |
| `invalid_argument` | `counter` | an `Add` with a `delta` below 1 or a `ceiling` below 0 (`delta`, `ceiling`), or a `Restore` of an item with a counter below 0 (`items[i].item.counter`) |
| `invalid_argument` | `idempotency_key` | an `Add` with an idempotency key that is not 1 to 64 bytes of printable ASCII without a space (`idempotency_key`) |
| `unimplemented` | `idempotency_key` | an `Add` with an idempotency key on a driver that declares `counter_idempotent: false` |
| `resource_exhausted` | `ceiling` | an `Add` whose sum would pass its ceiling (`ceiling`); nothing is written |
| `unimplemented` | | `Add` on a driver that declares `counter: false` |
| `unavailable` | `engine` | the engine is down or cannot answer at the asked level, or the outcome of a write is unknown to the driver (an answer lost after the request was sent): such a write may have been applied, and a caller reads to learn which. A refusal that says nothing was written (`aborted`, `resource_exhausted`) is never given for a write the driver cannot know the outcome of. The message is the reason only, never the engine's text |

## Drivers

| Driver | Engine | Durability | Counter (`Add`) | Idempotency key | Where it fits |
| --- | --- | --- | --- | --- | --- |
| [store/rqlite](../rqlite/README.md) | rqlite (replicated SQLite on Raft) | strict | yes | yes, a table of keys, the newest 128 of an item | a board or a local installation, one node or a cluster |
| [store/memory](../memory/README.md) | a map under a mutex | lossy: a restart loses every write | yes | yes, the newest 128 keys of an item | tests, and a consumer that needs no backend |
| [store/dynamodb](../dynamodb/README.md) | DynamoDB | strict | yes | yes, the newest 16 keys of an item by default, up to 128 (N to 2N) | AWS, serverless; a Go library that links into a Lambda function; no change log |
| [store/postgres](../postgres/README.md) | PostgreSQL | strict: an acknowledged commit survives a crash; a failover keeps it with a synchronous standby, which is the host's | yes | yes, a table of keys, the newest 128 of an item (an option) | Kubernetes on CloudNativePG, or any PostgreSQL; a Go library or a sidecar |

All four serve `Restore` when their host turns it on.

## A scoped handler

A host that keeps several tenants in one store gives each a key prefix. The Go package `atoom.id/store/scoped` ([record 0043](../../docs/decisions/0043-a-scoped-handler-of-the-item-port.md)) does it once and tests it: `scoped.New(inner, "site-a/")` is a handler of this port over a client `inner` of any driver, and `Handler()` mounts it as a driver is mounted (a socket, or an in-memory transport); the tenant's client is the generated one, and its keys carry no prefix.

- **Keys.** `Get`, `Add`, and the keys of the conditions, puts and deletes of `Transact` get the prefix; the keys of an answer lose it. The empty key is `invalid_argument` with the reason `address`, as at a driver. A key that spells another tenant's prefix, `..` or a rooted path is only bytes of the tenant's own key: the driver keeps `site-a/` + those bytes.
- **`Query`.** The request's prefix (empty too) and page token get the prefix, so a listing never leaves the scope; the next page token and the keys lose it. An index entry is left as it is: the driver lists it "under the key prefix", which is now the tenant's.
- **`TailLog`.** The rows of keys outside the scope are dropped and the others lose the prefix. The sequence of a row is the driver's, so a tenant sees gaps where other tenants wrote, and the log head and epoch of a `Query` are the store's.
- **`Restore`** is refused (`unimplemented`, reason `restore`) unless the host turns it on for the scope, `scoped.New(inner, "site-a/", scoped.AllowRestore())`, also when the driver serves it: a tenant that can name versions could bring back its old ones. `Capabilities` says `restore: false` then. The host that restores a tenant makes a handler of its own for that work and does not give it to the tenant.
- **`Export`** is refused (`unimplemented`, reason `export`) unless the host turns it on for the scope, `scoped.New(inner, "site-a/", scoped.AllowExport())`, also when the driver serves it, and `Capabilities` declares no `export` then. The items are no secret from the tenant, which reads them with `Query`; the reason is the place an export takes. A driver that runs one export at a time (`store/rqlite`, `store/postgres`) would let a tenant that reads slowly hold that place and block the backups of the others until the maximum duration ends it. Turned on, the export is of the scope only: each prefix gets the scope before it, none is the whole scope, and the keys lose it. The count and the hash of the `end` are of what the caller got. A handler with it is for the host's backup job; the driver itself has no switch.
- **The prefix** is 2 to 256 bytes of printable ASCII without a space and ends in `/`, so that `a/` is never a prefix of `ab/`. Two scopes must not nest.
- **Refusal.** A driver's answer that names a key outside the scope is `internal` with the reason `scope`, and nothing of it is passed on. Every other refusal is the driver's.
- **Not an access control.** Whoever holds the client of the driver reads every scope; a boundary the engine enforces is another question (#144).
- **The kit** is the package `store/scoped/scopedtest`, test support run by the tests of `store/dynamodb` (DynamoDB Local) and `store/postgres` (PostgreSQL), and over a small store of its own in `store/scoped`.

## The call context

Every call carries the deadline and the correlation id of the request it is part of, `TailLog` included. The rules are on [the call context](../../docs/call-context.md). A Rust client: `ItemServiceClient::new(c.transport(), c.config())` over `atoom_socket::dial`; a Go client: `storev1alpha1connect.NewItemServiceClient(hc, url, call.ClientOptions()...)`.

## A driver of your own

Serve `ItemService` (Go: implement `storev1alpha1connect.ItemServiceHandler`; Rust: implement the `ItemService` trait of the crate `atoom-store`), serve it on a socket or mount it in a process, and run the kit against it: `store-conformance --socket PATH`. A driver passes the suite or it is not a driver. The kit speaks the contract only, so the driver may be written in any language.
