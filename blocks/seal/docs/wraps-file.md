# The file of the wraps of a store

The [`seal` block](seal-block.md) keeps each data key as wraps in the store. Package `atoom.id/blocks/seal/wrapsfile` writes them to a file, checks such a file and loads it into an empty store ([record 0103](../../../docs/decisions/0103-the-wraps-of-a-store-in-a-file.md), proposed).

`Export`, `Read`, `Import`, `Abort` and `State` are the package's calls. While an import is not finished, [the block refuses](seal-block.md#while-a-store-is-imported) to serve from the store.

Only [proven wraps](seal-block.md#proven-wraps) are in the file. Wraps of the first form stay out: they would not open after an import.

**This file cannot hold [data keys under the root](seal-block.md#data-keys-under-the-root).** Such a data key is a blob under a root, not a wrap for a recipient. `Export` refuses a store that has one (`under_root`), also where wraps from before a move to the root still stand beside it and also where there is no wrap at all. No option leaves them out: a file of the old wraps would look whole and hold none of the keys in use. A host that went back from the root to wraps removes the items under `rootkey/` with the engine's own tool, once it needs nothing that was sealed under them; `Erase` removes the wraps of the scope too.

## The form

UTF-8, one JSON object on each line, each line ends with `\n`. The order is: the header, all marks, all wraps, the end. Marks and wraps are each in the byte order of the store key they stand for (`<scope or ->/<purpose>/<generation>/<recipient>`), strictly rising, so generation 10 comes before 9. Binary values are base64url without padding. A scope `-` is the installation's own.

| Line | Members (all required unless said) |
| --- | --- |
| header | `format` = `atoom.seal.wraps.v1`; `installation`; `domain` (the domain of the proven wraps); `keys`: a list of `{label, public}` (97 octets, SEC1), one for each label that a wrap names, as recipient or maker, and no other, in strictly rising byte order of the labels; `wraps`, `marks`: the counts of the lines of each kind; `first_form`, `unreadable`: the items of the store that were left out of the file on purpose ([below](#what-was-left-out)), both 0 in a whole file |
| mark | `{"mark":{scope, purpose, generation}}` |
| wrap | `{"wrap":{scope, purpose, generation, recipient, maker, ephemeral (97 octets), wrapped (40 octets)}}` |
| end | `{"end":"<SHA-256, lower-case hex, of all octets before this line>"}` |

An example with made-up values, long strings cut:

```text
{"format":"atoom.seal.wraps.v1","installation":"demo-1","domain":"atoom-wrap-v2","keys":[{"label":"aaaa…","public":"BAx1…"},{"label":"bbbb…","public":"BJ9q…"}],"wraps":1,"marks":1,"first_form":0,"unreadable":0}
{"mark":{"scope":"t-17","purpose":"data","generation":1}}
{"wrap":{"scope":"t-17","purpose":"data","generation":2,"recipient":"bbbb…","maker":"aaaa…","ephemeral":"BKc0…","wrapped":"n3Vh…"}}
{"end":"5f1c…"}
```

A label is that of the block: the lower-case base32 of the RFC 7638 thumbprint of the key. `scope` and `purpose` pass the block's own rules for them, so no line names a key outside `wrap2/` and `mark2/`. `generation` is a plain integer, 1 to 4294967295.
A member is never added to this form. Another form takes another `format`, which a reader of this one refuses.

**The file holds no time.** Put the time of the export into the name of the file, and beside the sum that you record. Put the version of the program that wrote it there too: the file does not hold that either. The same store gives the same octets, so two exports with no change between them have one sum.

### What was left out

| Header member | What it counts | `Export` leaves them out with | `Read` takes such a file with |
| --- | --- | --- | --- |
| `first_form` | items under `wrap/`, each one wrap of the first form | `SkipFirstForm` | `AcceptFirstForm` |
| `unreadable` | items under `wrap2/` and `mark2/` that `Export` cannot read whole and did not put in the file | `SkipUnreadable` | `AcceptUnreadable` |

Both count items, not data keys: one data key has an item for each recipient. A mark that `Export` cannot read whole and that the block takes for a mark has its line in the file, so it is not left out and not counted here (`Report.MarksNotWhole` counts it at the export). The two are apart because they mean different things. A store that still has wraps of the first form gives `first_form` at every export; `unreadable` says that something in the store is damaged, or was written by a later release.

## Limits

| Limit | Value |
| --- | --- |
| wraps (`Limits.Wraps`) | 10,000,000 unless the caller says otherwise |
| marks (`Limits.Marks`) | 1,000,000 |
| octets of the file (`Limits.Bytes`) | 8 GiB |
| the header line | 128 KiB, fixed |
| any other line | 4096 octets, fixed |
| keys in the header | 256, fixed |
| installation | 1 to 1024 octets, fixed |
| domain | 1 to 64 octets, fixed |
| wrap lines of one data key | 99, fixed |

The keys in the header are the recipients and the makers that wraps name, former ones included. A `Rewrap` with `remove_unlisted` takes recipients and former makers out of the store.

A store over a driver with the port's 256 operations, as `store/postgres`, takes up to 128 recipients of one data key ([the most recipients](seal-block.md#the-most-recipients)). With 100 or more of them it cannot be exported (`limit`).

An import writes the wraps of one data key in one transaction, and 99 items with a condition on one more are what the strictest driver of the port takes. So a file with more lines for one data key is refused (`limit`), by `Read` and by `Export` alike, before anything is written anywhere.

The same `Limits` go to `Export` and to `Read`. `Export` checks its file with `Read` before it hands it out, so no file is made that those limits cannot read. A caller that raises them raises both. A wrap line is about 440 octets, so five million wraps are a file of more than 2 GB. `Read` does not hold it: its memory holds the keys and counters only.

## Reading

`Read(r, expect)` reads an `io.ReadSeeker` from its start, line by line, and takes the file whole or not at all. It needs no private key and no store, and it opens no wrap. What it returns is the counts of what an import would take and skip, and the file's sum. The `*File` keeps the reader, which `Import` and `Abort` read again.

A refusal is a `*wrapsfile.Refusal`: a reason, the line, and never a value in its message.

| Reason | When |
| --- | --- |
| `format` | another or unknown `format` |
| `encoding` | not UTF-8, not one JSON object, a member twice |
| `member` | a member unknown or missing; a line of an unknown kind |
| `value` | a type, a length, a pattern, base64 |
| `limit` | a line, a count or the file is beyond its limit |
| `installation`, `domain` | not the configured one |
| `order` | lines or the labels of `keys` not sorted, or one of them twice |
| `count` | another number of wraps or marks than the header says |
| `cut` | no end line, or no last `\n` |
| `sum` | the end line has another sum than the lines before it |
| `trailing` | octets after the end line |
| `expected_sum` | not the sum that the caller recorded |
| `label` | a label that is not the thumbprint of its key, one that `keys` lacks, or a key of `keys` that no wrap names |
| `key` | not a point of P-384 |
| `maker` | empty (the first form), or neither trusted nor revoked |
| `uncovered` | a data key is left with no wrap for any configured recipient; `Refusal.Keys` names up to 100 |
| `unreadable` | the header says that items that could not be read whole were left out, and `Expect.AcceptUnreadable` is not set; `Refusal.Count` |
| `first_form` | the header says that items of the first form were left out, and `Expect.AcceptFirstForm` is not set; `Refusal.Count` |

## Who is trusted

The installation, the domain, the recipients, the former and the revoked makers, the erased lines and the expected sum come from the reviewed configuration of the host, never from the file. The file's `installation` and `domain` are only compared. A public key in `keys` is only a name to find the configured key by.

- A maker is trusted when it is among `Recipients` or `FormerMakers`. A key in `RevokedKeys` is not, whatever else lists it: its wraps are skipped. A maker that is in none of the three refuses the file.
- A wrap for a recipient that is not configured is skipped, so a removed machine does not come back.
- A maker is trusted because it is a configured recipient or a former one. So whoever can use the private key of one, the recovery key included, can put a data key of their own into the file or the store, and a host that holds that key opens it and `Rewrap` passes it on.
- A line in `Erased` (a scope and a purpose) is skipped in every generation, with its marks.
- A data key in `Missing` (a scope, a purpose and a generation) may be left with no wrap for any recipient: the rest of the file is taken. It is the way out on the day when one data key is not covered and the others are needed. Every other such key still refuses the file. The key that is let go is not in the store after an import, so read [After an import](#after-an-import) for it as for a lost one.
- In `Erased` and `Missing` the installation's own scope is the empty one. `Read` refuses a scope `-`, and a scope or purpose that no line can have.

**Check a backup** by reading it with the recovery key as the only recipient, and the public keys of the makers in `FormerMakers`: `uncovered` says that a data key in the file has no wrap for the recovery key. It cannot see a data key that has no line at all.

**A check with no key does not prove that the file opens.** `Export` and `Read` compare the installation and the domain with what they are told, and open nothing. An `Installation` or `Domain` that is wrong in the job of the export gives a file that a `Read` with the same mistake takes, and no wrap of it opens. Rehearse once: import a file into a spare store and `Open` one value with the key that is to open it.

## Export

`Export(ctx, items, w, options)` writes the file of the block's items under `KeyPrefix`. It writes to temporary files, checks the result with `Read`, and only then copies it to `w`. On any failure before that, `w` gets nothing; when the copy to `w` itself fails, what `w` has is not a file, and `Read` refuses it. The temporary files take about twice the size of the file, and about 2.4 times where the items are read twice, as the first pass is kept too. They have mode 0600 and are removed at the end; a process that is killed leaves them.

The header needs a public key for each label that a wrap names, as recipient or as maker, removed ones included: give them in `Keys` (and `Require`). The items hold labels only.

**An item that cannot be read whole refuses the export** (`unreadable`): one under `wrap2/` or `mark2/` with another key form, a value that does not decode or does not match its key, a mark that marks nothing, or a field that this release does not know. A field of a later release may be needed to open a wrap, so an older job must not drop it in silence: update the job. `Refusal.Keys` names up to 100 data keys, those whose item's key can be read. With `SkipUnreadable` such items are left out and counted (`Report.Unreadable`); a mark that the block would take for one (it does not decode, or has an unknown field beside `compromised`) keeps its line (`Report.MarksNotWhole`). A data key of which every wrap is left out is not in the file at all, which `Require` cannot see.

**Update the export job together with the block.** A later release may keep items of a new kind under the prefix, which an older job does not ask for and leaves out without a word.

What the options leave out on purpose, these items and, with `SkipFirstForm`, the wraps of the first form (`Report.FirstForm`), is counted in the report and in the header ([what was left out](#what-was-left-out)). `Read` refuses such a file unless the caller accepts it.

| Reason | When |
| --- | --- |
| `nothing` | there is no wrap to write |
| `first_form` | there are items under `wrap/`; with `SkipFirstForm` they are left out, and counted |
| `unreadable` | an item cannot be read whole; with `SkipUnreadable` it is left out, and counted |
| `under_root` | there is an item under `rootkey/`: a data key under the root |
| `unknown_label` | a wrap names a label with no key in `Keys` or `Require` |
| `uncovered` | a data key lacks a wrap for a key of `Require` |
| `export` | the store gives no snapshot, and `NoChanges` or `Require` is missing |
| `changed` | between the two passes something was written over or deleted |
| `importing` | the marker of an unfinished [import](#import) is there: a half-imported store is no backup. A snapshot reads it with the items; two passes look after the first pass and after the last read |
| `limit` | more than `Limits` takes |
| `store` | a store call failed |

### The copy beside a running host

Where the store gives a snapshot export (`store/memory`, `store/postgres`, `store/rqlite`), the file is the store at one moment. Keys made after it are not in it.

Where it does not (`store/dynamodb`, whose export is an `INTERVAL`; a handler that serves no `Export`), or where the caller sets `Pages`, the items are read twice through `Query`, and the second pass reads the wraps and then the marks. Every item of the first pass must be in the second with the same version and value; new items are taken in. For this the caller sets:

- `NoChanges`: no `Erase`, `Rewrap` or `MarkCompromised`, and no `Import` or `Abort`, runs meanwhile. A host pauses its `Rewrap` timer.
- `Require`: the recipients that every data key must have a wrap for, as a recovery key.

So every item of the first pass was there at the moment between the passes, and the file is a state that existed, plus later keys. The marker of an [import](#import) is looked for after the first pass and after the last read. With no `Import` and no `Abort` running, as `NoChanges` states, an item and then no marker says that no import is under way, and none can begin while that item is there. **A first pass that reads no wrap and no mark gives no file** (`nothing`), whatever the second would read: an import that begins and ends in between would be read in part. It finds a broken promise of `NoChanges`, and the one write over a wrap that a call makes by itself (a `Mac` of a purpose with `ReplaceUntrusted`, over an untrusted wrap). **It does not find** a change after the second pass has read the item, as no copy does (give erased lines to `Erased`), or a new key that was read in part, for a recipient that `Require` does not name (a `Rewrap` mends it).

### The rights of the job

The job reads only and needs no key of any kind. The store port has no rights of its own for each call, so the job runs the driver itself with a login of its own at the engine:

- `store/dynamodb`: `dynamodb:Query` on the table. It can read the whole table.
- `store/postgres`: connect, `USAGE` on the schema, `SELECT` on the tables of the items and entries.
- `store/rqlite`: its `Export` writes (it copies into tables and drops them), so a job that may only read sets `Pages`.
- `store/memory`, or any driver behind a socket of a host: who reaches the socket has every call.

## Import

An import goes into an **empty store only**: no item at all under `KeyPrefix`, in any driver of the port.

```go
f, err := wrapsfile.Read(file, expect)
report, err := wrapsfile.Import(ctx, items, f, wrapsfile.ImportOptions{InstancesStopped: true})
```

`InstancesStopped` states that every instance of the block that uses the store is stopped. `Import` refuses without it. **Update every instance that shares the store before an import, or keep it stopped:** an older release does not look for the marker, and an instance that has used the store serves what it holds without looking ([the block's side](seal-block.md#while-a-store-is-imported)).

While an import is not finished, two more items are under the prefix. **The marker** `<prefix>import` holds the sum of the file, the number of wraps and marks, whether the store was found empty, and the run, a random value of the call that wrote it. **The fence item** `<prefix>import/<run>` stands for that run: each write of the marker makes a new one and deletes the one before, and the removal of the marker deletes it, in the same transaction. The steps:

1. The marker and its fence item are written, on condition that there is no marker. Where there is one, of the same file, the call goes on; of another file, it is refused.
2. Unless an earlier call has done it, the whole prefix is listed. Anything but the marker and fence items: the marker is removed, and the answer is `not_empty`. The marker comes first and the look second, so that no key comes in between.
3. The marker is written again with a new run: an earlier call that is still running is stopped by it.
4. The marks and then the wraps are written, in transactions of at most 99 items, the wraps of one data key together. Each transaction holds the condition that the fence item of this call is there, and for each item that there is none. An item that is there with the value of its line is left as it is; another value is `differs`.
5. The prefix is listed again, and it must be the marker, the fence item and exactly what the file gives.
6. The marker and the fence item are removed.

**A call that is late** does nothing once another `Import` or `Abort` has written or removed the marker: its fence item is gone, and no run is used twice. This holds for lines, deletes, the writes of the marker and its removal. The marker's own version would not do it, as a version starts at 1 again when an item is made anew. One write holds no run, the first write of a marker, which holds only that there is none: one that arrives late leaves a marker that is not yet checked. It says nothing of the store, and `Abort` with its file removes it and nothing else.

**A fence item with no marker** is what is left when somebody removes a marker by hand. It blocks nothing, and `Export` leaves it aside. The next `Import` of an otherwise empty store deletes it.

**A marker with no fence item** is left when somebody removes the fence item by hand. Every `Import` and `Abort` then answers `fenced`: nothing shows which call holds the marker. A person removes the marker too. `State` says before that whether the store had been found empty (`Checked`): only then is everything else under the prefix of the import, and the prefix is emptied.

**A second export proves a whole import.** Where the file's `first_form` and `unreadable` are 0 and the import skipped nothing, an export of the store directly after it, with the same installation, domain and keys, gives the same octets. Compare its sum with the recorded one.

**With any error but `not_empty` the marker stays,** once it is there. Call `Import` again with the same file, and it goes on; the report counts what was there already. Or call `Abort`. One case ends with no marker and an error: when the answer of the removal of the marker is lost, the import is whole, `State` answers nil, and a further `Import` answers `not_empty`.

`Abort(ctx, items, f, wrapsfile.AbortOptions{})` removes an unfinished import. Where the store was not yet found empty, it removes the marker only: the store may be a full one, even the source of the file. Else it deletes the items that equal a line of the file, also of a line that the expectation of `f` would skip, each at the version it read, and the marker last. Anything else under the prefix stays, with the marker, and the answer is `foreign`: a person looks. With no marker it does nothing. Without the file: where `State` says `Checked`, everything under the prefix is of the import, and a person empties the prefix. Where it does not, the store may be a full one: a person removes only the marker and the items under `<prefix>import/`.

`State(ctx, items, wrapsfile.StateOptions{})` returns the marker, or nil. A host that wants to refuse its start while an import is not finished calls it:

```go
m, err := wrapsfile.State(ctx, items, wrapsfile.StateOptions{})
if err != nil || m != nil {
    return fmt.Errorf("the store is away, or an import is not finished (%v)", err)
}
```

**A file that changes under an import** is refused (`sum`): `Read` keeps the sum of each part of 256 KiB, and a later pass gives out nothing of a part before it has that sum again. So nothing is written that `Read` did not check. The marker stays.

| Reason | When |
| --- | --- |
| `nothing` | the expectation takes no wrap of the file; nothing is written |
| `not_empty` | the store holds an item under the prefix; the marker is removed |
| `other_file` | the marker is of another file |
| `importing` | there is a marker that this release does not read |
| `fenced` | another `Import` or `Abort` took over, or the marker was removed |
| `differs` | an item is there with another value than its line; `Refusal.Line` |
| `foreign` | the prefix does not hold exactly what the file gives; `Refusal.Count` says how many items and lines, `Refusal.Keys` which data keys |
| `sum` | the file is not the one that `Read` checked |
| `store` | a store call failed, or its answer was lost; `errors.Unwrap` gives the error of the call |

## What the file does not hold

- Values, envelopes and anything sealed: they are the host's.
- Wraps of the first form, data keys under the root, signing keys and wrapped signing pairs.
- The counters of the seal limit, which start at zero after an import.
- What was made after the copy.

All wraps and the names of all scopes are in it: keep it inside a sealed file. Alone it opens nothing. With a recipient's private key, or the use of it, it opens every data key in it, also erased ones, until the file is destroyed. The sum finds damage, not a change by somebody who can write the file: record the sum outside the file and give it as `Expect.Sum`.

`Read` and `Import` seek in the file, so the sealed file is opened first. Put the opened copy in memory, or in a folder that only this job reads and that is wiped afterwards.

## To restore

The course for the day when the store is lost, alone or with the main key. Do the steps in this order.

**Is the store still there, and only the main key lost? Do not empty it and do not import.** It holds the keys made since the copy, with their wraps for the recovery key. Stop every instance, take a copy of the store with the engine's own tool, and do steps 5 to 8 on the store as it is. Keep every machine that goes on in `Recipients`: step 6 removes the wraps of all others.

**Before that day.** The package is a library: build the small program that calls `Read`, `Import`, `Abort` and `State`, and rehearse the steps into a spare store. Keep, outside the store: the file and its sum, the installation and the domain, the public keys of every recipient and maker, the erased lines, and the highest numbers that were used.

1. **Stop every instance** that uses the store, and update each to the release of the program. None starts until a step below says so.
2. **Keep a copy of what is there. Then take an empty store:** best a new table, schema or database; else remove every item under the prefix with the engine's own tool. `Erase` of every scope, the installation's own included, also leaves nothing, but it takes a running instance, which is stopped again after it.
3. **Read the file** with `Sum`, `Erased`, and `Recipients` = the recovery key alone, `FormerMakers` = the old main key and every other key that made a wrap. Look at the report. A refusal `unreadable` or `first_form` says how many items the file does not have: accept it only when you know why. (Where the main key is not lost, take `Recipients` = every machine that goes on and the recovery key, `FormerMakers` = the makers that left, import, start one instance as before, open a value of every purpose, and go on at step 8.)
4. **Import** with `InstancesStopped`. After an error, call it again with the same file, or `Abort`.
5. **Start one instance with the recovery key as its wrapping key,** before any service calls it: `Recipients` = itself and the new main key's public key, `FormerMakers` as in step 3, no purpose with `ReplaceUntrusted`. It declares the data-key purposes; the file holds no signing key. **Open a value of every seal purpose, and make a hash of every `Mac` purpose with `existing`** and compare it with a known one.
6. **`Rewrap` with `remove_unlisted`** on that instance. It writes the wraps for the new main key, writes the recovery key's own wraps again as its maker, and removes those of the old main key. It must answer without an error, and no `wrap.untrusted` fact may be told. Stop the instance.
7. **Take the recovery key out again:** start an instance with the new main key, with `Recipients` = itself and the recovery key and no former maker, and open the same values. The recovery key then goes back to where it is kept: no running instance holds it, and it stays in `Recipients`.
8. **Before the services start,** do what the table under [After an import](#after-an-import) says for what was lost since the copy: floors, marks and rotations. Then start the services, and take a new export.

## After an import

What a host does after an import, and what it should know when it plans its backups:

- **Stop the services first**, and update every instance before the first import.
- **To open with the recovery key alone:** run the block with it as the wrapping key, with the old main key's public key in `FormerMakers`. Set `FormerMakers` before the first call. `Rewrap` then writes wraps for a new main key.
- **A wrap that does not prove is never used, and stays as it is.** Without `FormerMakers`, every wrap of the old main key is such a wrap for a block that runs with the recovery key alone, and every call is refused (`unavailable`, reason `wrap`). Where an older generation of the line does prove, `Seal` goes on under that, and a `Mac` that names no generation answers a hash under it without an error, also with `existing`: the only sign is the fact `wrap.untrusted`. A `Rewrap` does not mend such a wrap, and does not fail over it. **A purpose with [`ReplaceUntrusted`](seal-block.md#proven-wraps)** is worse: there a `Mac` of a number that the caller names, by a caller who may make keys, writes a new key over the wrap without an error, where this instance is the only recipient, and the hash then differs from before. Take that option out of the configuration until `FormerMakers` is set and a value of every purpose has opened, or ask with `existing`.
- **What was lost since the copy stays lost**, and before the first seal the host acts:

| Lost | What happens | What the host does |
| --- | --- | --- |
| a data key, sealed values | they do not open; nothing wrong opens | keeps the highest number used in its own records, and sets `ScopeMinGeneration` to it, so `Seal` refuses until a `Rotate` |
| a data key of `Mac` | **no error:** the line goes on under an older generation, or the number is made again, and the hash differs | sets `ScopeMinGeneration` to the highest number it used, so `Mac` refuses until a `Rotate`; `existing` refuses only where the line has no key. A new generation gives other hashes than the lost one |
| a number that the caller names (a month) | made again, silently | uses `existing` for old periods; there is no floor for it. For a period still running only the host's records say whether a key was there |
| counters | the seal limit starts at zero | rotates each seal purpose once |
| a mark | that generation can be current again | sets a floor above it, or marks it again |
| an erase | the file brings the key back | gives the line in `Erased`. It skips every generation, also of a scope made again: use a new id for a new tenant. Ages out old files |

Nothing forces these steps.
