# The item suite

The cases of `item_suite`, in the order they run. Each one speaks the contract and nothing else, over a client of the kit.

| Case | What it holds a driver to |
| --- | --- |
| `capabilities` | the driver names its engine; one that does not serve the call is taken to offer every call but `Restore` and `Export` |
| `an_unknown_name_is_refused` | a `Transact` with a field that the contract does not declare, in JSON at the top and inside a put, and in binary, is `invalid_argument`, reason `unknown_name`, with its place in `field_path`. A driver behind a host that switched the rule off does not pass the case for unknown names |
| `durability` | the driver declares a durability of [record 0012](../../../docs/decisions/0012-store-durability.md), `strict` or `lossy`, and the one the run expects (`--durability`); a driver that declares none (one from before the field) is skipped unless the run expects none, and a value the record does not name fails |
| `durability_survives_restart` | always skipped here, with the reason: the kit cannot crash an engine behind a socket. A driver's own test runs `durability_before_crash`, crashes and restarts its engine, and runs `durability_after_restart`, which finds every acknowledged write at its version and, for a driver that serves `Add`, the counter that five acknowledged adds left, at its version (the rqlite driver's test does) |
| `item_round_trip` | a put is read back with its bytes, version 1 and its index entries |
| `create_if_absent_twice` | a conditional create succeeds once; the second is `aborted/version` |
| `update_at_version_and_stale` | an update at the current version succeeds and raises the version; a stale one is refused |
| `delete_at_version` | a delete at a version, and the refusal of a stale one |
| `transact_all_or_none` | a failed condition applies nothing; the field path names the first that failed |
| `one_put_one_condition` | the counter shape: one put with one condition is one conditional update |
| `expiry` | an item past its expiry is absent to a read, a listing and a condition, and a put over it continues its version; on DynamoDB Local the case is retried once, see below |
| `version_never_decreases` | a version never goes back while the engine still holds the item: not across an expiry and a create over it, however often (a delete, or a sweep that freed the row, starts the key again, and the suite cannot make an engine sweep). No step writes an item already past its expiry: an expiring step gives an expiry 1 to 2 seconds ahead (one millisecond past a whole second) and the case waits it out, so a background sweep has had no time to free the row. A create over an expired item that still starts at 1 may have met a sweep, so such a run is made again under a key of its own, three runs at most; a driver that reuses versions without a sweep starts at 1 on every run and fails, and any other fall fails at once. On DynamoDB Local the case is also retried once, see below |
| `expiry_out_of_range` | an `expires_at` beyond what milliseconds in 64 bits hold is the bound (`rules::ts_to_ms` saturates, never wraps): a put answers the expiry the engine keeps (the largest or the smallest), the far-future item is live and the far-past one absent, and for a driver that serves `Add` a counter made with a far-future expiry keeps counting |
| `prefix_query_order_and_paging` | key order, the default and maximum page size, a negative one (`argument` at `page_size`), the page token |
| `index_query` | a query by index entry, in key order, under the prefix |
| `query_from_any_token` | a page token is any key under the prefix, of an item or not: before the first, between two, equal to one, longer than one, after the last, and the prefix itself. The listing holds every greater key once, in order, by prefix and by index entry, in pages of 1 and of 500 |
| `log_order_and_from_sequence` | the change log in order; a `TailLog` from a sequence and from 0 |
| `sequence_expired` | a sequence the log does not hold is `failed_precondition/sequence_expired` |
| `query_log_head` | every query names a log head, never 0, and a tail from it misses nothing the page shows |
| `log_epoch` | every query names an epoch, never 0, the same one while the log lasts; a tail is good only under it |
| `linearizable_query` | after each of fifty acknowledged writes, a listing at `linearizable: true` holds all of them |
| `expired_delete_is_logged` | an item written with a log row is logged when it is removed, whatever the path, a delete of an expired item that is not swept yet included; one written without a log row leaves none |
| `transact_logs_atomically` | the row of a change is written in the transaction of the change: a refused transaction leaves no row, one that holds leaves one row for each put and delete with `log` and nothing else |
| `concurrent_takers_one_winner` | takers racing for one key with the same condition: one wins and the others are refused, at the creation and at each takeover, and the winner's version is the next one |
| `no_log_is_refused` | for a driver that declares no change log: `TailLog` is unimplemented, a put or delete with a log row is `unimplemented/log` and writes nothing |
| `counter_add_and_ceiling` | `Add` answers the counter and the version; a sum past the ceiling is `resource_exhausted/ceiling` and writes nothing, a first add included; a `delta` below 1 or a `ceiling` below 0 is `invalid_argument/counter`; an add keeps the value and the indexes of an item, a read and a listing show the counter, and a put over it starts it again at 0 |
| `counter_concurrent_adds` | eight callers make ten adds of 1 each, at once, to one counter with a ceiling of 50: each of 1 to 50 is answered to exactly one add (no unit is lost or counted twice), with a version of its own, the other 30 are refused with `ceiling`, and the counter ends at 50 |
| `counter_expiry` | a counter past its expiry is absent, and the next add starts it again from 0 under its own ceiling (the version continues, or starts at 1 where the engine swept the row); the add that makes a counter gives it its expiry, and a later add keeps it, whatever it passes |
| `counter_idempotent_declared` | with `--counter-idempotent`, the driver must declare `counter_idempotent` and a `counter_idempotent_keys` of 1 to 4096 ([record 0044](../../../docs/decisions/0044-an-idempotency-key-on-add-and-count.md)); skipped without the flag |
| `counter_idempotent_repeat` | a repeat of an add with the same idempotency key adds nothing and answers the first answer (counter, version, `replayed`), whatever the `delta` and `ceiling` of the repeat and the counter by then; an add that makes the item and one that changes it both record the key; two keys add twice; an add with no key counts every time |
| `counter_idempotent_concurrent` | eight callers send one add with one key at once, to an item that is not there and to one that is: it is added once, every caller is answered the same counter and version, and exactly one as the first; eight keys at once are added once each |
| `counter_idempotent_keys` | the scope of a key is the item: the same key on another item is another add |
| `counter_idempotent_refusal` | a refusal at the ceiling repeated stays refused and writes nothing; the repeat of the add that was made is still answered at the ceiling; a key that was only refused counts when a higher ceiling lets it, once |
| `counter_idempotent_forgotten` | a put starts the counter again and forgets the keys; an item made again after its expiry counts the key as new |
| `counter_idempotent_newest` | the driver keeps the newest N keys it declares (`counter_idempotent_keys`) and no more than 2N, and refuses no add for the number it holds: 2N+1 distinct keys all count, the newest N answer as repeats after N+1 keys and after 2N+1, and the first key, replayed after 2N newer ones, counts again |
| `idempotency_key_is_checked` | a key with a space, a non-ASCII byte or more than 64 bytes is `invalid_argument/idempotency_key` and writes nothing; one of 64 is served |
| `no_counter_is_refused` | for a driver that declares no counter: `Add` is `unimplemented` and writes nothing |
| `no_idempotency_is_refused` | for a driver that serves counters and declares no `counter_idempotent`: an `Add` that names a key is `unimplemented/idempotency_key` and writes nothing |
| `restore_declared` | with `--restore`, the driver must declare `restore`; skipped without the flag |
| `restore_keeps_the_item` | a restored item is read back with its version, value, expiry, index entries and counter, by its key, in a listing and by its index, and the next change adds one to its version |
| `restore_counter_goes_on` | an add to a restored counter goes on from it, and an idempotency key that was used before the restore adds again; needs `counter` |
| `restore_touches_nothing_held` | an item that is there, live or past its expiry and not swept, is `TAKEN` and stays as it is, whatever version the request names |
| `restore_twice_is_same` | half of a request, then the whole: `SAME` for the half that is there, `RESTORED` for the rest; then `SAME` for all. The order and the repeats of the index entries, and a part of a millisecond in the expiry, are no difference |
| `restore_compares_the_whole_item` | an item that differs in one thing only (the version, the value, the expiry, an index entry, the counter, and the `logged` mark where the driver keeps a log) is `TAKEN` and not `SAME` |
| `restore_of_an_expired_item` | an item past its expiry is `EXPIRED` and is not written |
| `restore_is_checked_whole_first` | a request with one bad item, a key twice or more than 100 items is refused with its field path, and nothing of it is written |
| `restore_logs_a_logged_item` | an item with `logged` leaves one put row, a `SAME` leaves none, and its removal is logged; needs `tail_log` |
| `restore_logged_is_refused` | for a driver that declares no change log: an item with `logged` is `unimplemented/log` and nothing is written |
| `restore_concurrent` | six callers send the same request at once: each item is `RESTORED` to one of them and `SAME` to the others, and is whole |
| `no_restore_is_refused` | for a driver that does not declare `restore`: the call is `unimplemented` and writes nothing (the reason is not held, since a driver from before the call gives none) |
| `export_declared` | with `--export`, the driver must declare that guarantee; skipped without the flag |
| `export_holds_every_item_once` | every item under a prefix comes once, in the order of its key, with every part of it as a `Query` shows it and its `logged` mark; an item past its expiry does not come; several prefixes give their union, no prefix gives the whole store |
| `export_guarantee_asked_for` | a driver that gives an interval refuses a caller who asks for a snapshot or says nothing (`failed_precondition/guarantee`) |
| `export_is_checked_whole_first` | more than 64 prefixes, a bad prefix and a guarantee the contract does not name are refused with their field path; the guarantee with the reason `unknown_name` where the server refuses unknown names |
| `export_is_one_point_in_time` | a writer runs from before the export is asked for until it is read, and in one transaction moves an amount between the first and the last item of an export of two prefixes, with an index entry that holds the amount, and moves a token by a delete under one prefix and a create under the other. In every round the amounts add up, each index entry is as its item and there is one token. 10 MiB that do not compress stand between the two items. It catches a driver that reads its pages, its prefixes or its index entries in transactions apart, as far as a write falls between them. For a driver that declares `SNAPSHOT` only |
| `export_caller_goes_away` | a stream dropped after its first batch, three times, leaves the driver free for the next export |
| `export_two_at_once` | beside an export that is being read, a second is whole or `resource_exhausted`; the first stays whole |
| `export_of_many_batches` | 20,000 small items come whole, in order, in batches that a `Restore` takes. The items are written and removed in transactions of 25, eight at once; one that is answered `unavailable`, as by an engine that throttles the load, is sent again, up to twelve times with a growing wait |
| `no_export_is_refused` | for a driver that declares no export: the call is `unimplemented` |
| `cleanup` | what the suite wrote is removed, so a driver that cannot delete does not pass |

`export_refuses_an_unknown_guarantee` is no case of the run: a driver's own test calls it over a client of a server with the rule on unknown names switched off, to see the driver's own refusal of a guarantee the contract does not name (`invalid_argument/guarantee` at `at_least`).

A case that needs the change log (`log_order_and_from_sequence`, `sequence_expired`, `query_log_head`, `log_epoch`, `expired_delete_is_logged`, `transact_logs_atomically`) is **skipped** when `Capabilities` says `tail_log: false`, and a counter case (`counter_add_and_ceiling`, `counter_concurrent_adds`, `counter_expiry`, and the idempotent ones) when it says `counter: false` (the idempotent cases also when it says `counter_idempotent: false`), and a restore case when it says `restore: false`, and the report says `SKIP` with the reason: the kit does not fail a driver for a call it did not declare and does not pass it for the call either. A run in which every case was skipped fails.

## The move between two drivers

`store-conformance move --from SOCKET --to SOCKET` (`move_suite(from, to)`) carries a set of items from one driver to another with `Export` and `Restore`, and back. Both drivers must serve both calls. What `Export` gives goes into `Restore` as it came, and its `logged` marks must be those the items were written with; the kit compares the two stores with `Query`.

| Case | What it proves |
| --- | --- |
| `move_fill` | the first driver holds the set: versions above 1, expiries with and without a part of a second, values that are empty, of every byte and large (just under the 380 KiB of the DynamoDB driver), several index entries of one name, counters, one item past its expiry and, where both drivers keep a log, `logged` items |
| `move_there` | every item is `RESTORED` and reads back equal, and a `logged` item leaves its put row |
| `move_again_is_same` | the whole move once more writes nothing: every item is `SAME` |
| `move_back` | the first driver is emptied of the set, and it comes back equal from the second |
| `move_cleanup` | what the move wrote is removed from both |

`tools/scripts/conformance-store.sh` runs it for each ordered pair of the engines it started.

## What the suite fixes beyond the proto comments

These are the choices the contract left open. Every engine makes them, and a consumer may rely on them. They are in the crate documentation of `atoom_store_conformance` and, as prose, in the [item port](../../docs/store-port.md).

- A key is printable ASCII without a space, at most 512 bytes.
- A page token is any valid key under the prefix: the page begins with the next greater key, and the key of the token need not exist.
- A condition expects `absent: true` or a version; `absent: false` and none are `invalid_argument/batch`. A failed condition is `aborted/version` with the field path `conditions[i]`.
- `Transact` applies conditions, then deletes, then puts. A key may be written or deleted once per request.
- `TailLog` from 0 starts after the newest row at the time of the call; a sequence beyond the newest or below the oldest kept is `sequence_expired`.
- A log has an epoch that a log made again does not keep.
- `Add` with an idempotency key ([record 0044](../../../docs/decisions/0044-an-idempotency-key-on-add-and-count.md)) is added once per item and key: a repeat answers the first answer with `replayed`, judged before the ceiling and after the arguments; a refusal is not remembered; a put and an expiry forget the keys; an item keeps the newest N keys (declared as `counter_idempotent_keys`, 1 to 4096), never more than 2N, and forgets the oldest without refusing an add.
- `Add` adds to a counter kept beside the value, in one conditional write: a `delta` of 1 or more, a `ceiling` of 0 or more, `resource_exhausted/ceiling` past it; an absent or expired item starts from 0 with the call's expiry, and a live one keeps its own.
- `Restore` takes a version of 1 to 2^62, because the engines keep a version in a signed 64-bit integer and the item must go on changing after its restore. An item past its expiry is `EXPIRED`, whatever the engine holds. `SAME` compares the expiry in milliseconds and the index entries as a set, and does not look at the idempotency keys the engine holds.

## What the suite cannot test

It cannot reset a driver's log, so that a log made again has another epoch is the test of each driver (the memory driver and the rqlite driver each have one). It cannot make an engine unavailable, so the `unavailable/engine` refusal is a driver test too. It cannot crash and restart an engine, so a declared `strict` is tested by the driver around a crash, with the two functions of the kit named above (the rqlite driver kills `rqlited` with SIGKILL and starts it on the same data directory; DynamoDB cannot be crashed from a test, and its `strict` is the service's).

## Running it

Against a socket: `store-conformance --socket PATH [--durability strict|lossy|none] [--counter-idempotent] [--restore] [--export snapshot|interval]`. From Rust: `atoom_store_conformance::item_suite(atoom_socket::dial(path)).await` (or `item_suite_expecting(client, Claims { .. })`), then `report`. `tools/scripts/conformance-store.sh` passes `lossy` for the memory driver ([record 0017](../../../docs/decisions/0017-the-memory-store-is-lossy.md)) and `strict` for the DynamoDB, PostgreSQL and rqlite drivers. It starts the memory and DynamoDB drivers, one PostgreSQL schema and one rqlite namespace with `--allow-restore`, and the other schema and namespace without it, so both answers of a driver are held. It passes `--export interval` for the DynamoDB driver and `--export snapshot` for the others. A driver in Go can run the binary as a test step; the contract is the same in every language.

## The one retry

Two cases, `version_never_decreases` and `expiry`, are retried once, and only when the driver under test runs on DynamoDB Local: `tools/scripts/conformance-store.sh` sets `ATOOM_CONFORMANCE_DYNAMODB_LOCAL=1` for that one run, and the kit reads it. The two names are a short allow-list in the kit (`RETRIED_ON_DYNAMODB_LOCAL`); no other case is on it. DynamoDB Local deletes expired items in a background sweep, and a sweep that frees the row between two steps of a case breaks it: the version starts again (the versions `[1, 2, 3, 1]` on the arm64 runner for `version_never_decreases`), or an item the case just wrote is not where it expects it (`expiry`), issue [#14](https://github.com/truvity/atoom/issues/14). On a failure the kit prints `RETRIED <case>: <first failure>` and runs the case again under keys of its own; the case passes only if the second run passes. Every other case and every other driver run once. The retry makes the run tell a real regression (it fails twice) from the race, and the `RETRIED` line keeps the race visible in the log. Since the fix of #14, `version_never_decreases` no longer writes an item already past its expiry and tells a sweep from a reused version itself (see its row above), so its retry is a second guard; `expiry` still writes one, and its retry is what keeps it from the race.
