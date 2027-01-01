# The file of the wraps of a store

The [`seal` block](seal-block.md) keeps each data key as wraps in the store. Package `atoom.id/blocks/seal/wrapsfile` writes them to a file and checks such a file ([record 0103](../../../docs/decisions/0103-the-wraps-of-a-store-in-a-file.md), proposed).

**What is built, and what is not.** `Export` and `Read` are built. **There is no import yet:** nothing in this repository loads the file into a store, and the block knows nothing of the file. The [last section](#after-an-import-not-built-yet) says what will hold after an import.

Only [proven wraps](seal-block.md#proven-wraps) are in the file. Wraps of the first form stay out: they would not open after an import. With [data keys under the root](seal-block.md#data-keys-under-the-root) there are no wraps, and `Export` answers `nothing`.

## The form

UTF-8, one JSON object on each line, each line ends with `\n`. The order is: the header, all marks, all wraps, the end. Marks and wraps are each in the byte order of the store key they stand for (`<scope or ->/<purpose>/<generation>/<recipient>`), strictly rising, so generation 10 comes before 9. Binary values are base64url without padding. A scope `-` is the installation's own.

| Line | Members (all required unless said) |
| --- | --- |
| header | `format` = `atoom.seal.wraps.v1`; `installation`; `domain` (the domain of the proven wraps); `keys`: a list of `{label, public}` (97 octets, SEC1), one for each label that a wrap names; `wraps`, `marks`: the counts |
| mark | `{"mark":{scope, purpose, generation}}` |
| wrap | `{"wrap":{scope, purpose, generation, recipient, maker, ephemeral (97 octets), wrapped (40 octets), now (optional, only true)}}` |
| end | `{"end":"<SHA-256, lower-case hex, of all octets before this line>"}` |

An example with made-up values, long strings cut:

```text
{"format":"atoom.seal.wraps.v1","installation":"demo-1","domain":"atoom-wrap-v2","keys":[{"label":"aaaa…","public":"BAx1…"},{"label":"bbbb…","public":"BJ9q…"}],"wraps":1,"marks":1}
{"mark":{"scope":"t-17","purpose":"data","generation":1}}
{"wrap":{"scope":"t-17","purpose":"data","generation":2,"recipient":"bbbb…","maker":"aaaa…","ephemeral":"BKc0…","wrapped":"n3Vh…"}}
{"end":"5f1c…"}
```

A label is that of the block: the lower-case base32 of the RFC 7638 thumbprint of the key. `scope` and `purpose` pass the block's own rules for them, so no line names a key outside `wrap2/` and `mark2/`. `generation` is a plain integer, 1 to 4294967295. `now` is kept for a later use; a reader ignores it, and `Export` never writes it.

A member is never added to this form. Another form takes another `format`, which a reader of this one refuses.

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

The same `Limits` go to `Export` and to `Read`. `Export` checks its file with `Read` before it hands it out, so no file is made that those limits cannot read. A caller that raises them raises both. A wrap line is about 440 octets, so five million wraps are a file of more than 2 GB. `Read` does not hold it: its memory holds the keys and counters only.

## Reading

`Read(r, expect)` reads an `io.ReadSeeker` from its start, line by line, and takes the file whole or not at all. It needs no private key and no store, and it opens no wrap. What it returns is the counts of what an import would take and skip, and the file's sum.

A refusal is a `*wrapsfile.Refusal`: a reason, the line, and never a value in its message.

| Reason | When |
| --- | --- |
| `format` | another or unknown `format` |
| `encoding` | not UTF-8, not one JSON object, a member twice |
| `member` | a member unknown or missing; a line of an unknown kind |
| `value` | a type, a length, a pattern, base64 |
| `limit` | a line, a count or the file is beyond its limit |
| `installation`, `domain` | not the configured one |
| `order` | lines not sorted, or a line twice |
| `count` | another number of wraps or marks than the header says |
| `cut` | no end line, or no last `\n` |
| `sum` | the end line has another sum than the lines before it |
| `trailing` | octets after the end line |
| `expected_sum` | not the sum that the caller recorded |
| `label` | a label that is not the thumbprint of its key, or one that `keys` lacks |
| `key` | not a point of P-384 |
| `maker` | empty (the first form), or neither trusted nor revoked |
| `uncovered` | a data key is left with no wrap for any configured recipient; `Refusal.Keys` names up to 100 |

## Who is trusted

The installation, the domain, the recipients, the former and the revoked makers, the erased lines and the expected sum come from the reviewed configuration of the host, never from the file. The file's `installation` and `domain` are only compared. A public key in `keys` is only a name to find the configured key by.

- A maker is trusted when it is among `Recipients` or `FormerMakers`. A key in `RevokedKeys` is not, whatever else lists it: its wraps are skipped. A maker that is in none of the three refuses the file.
- A wrap for a recipient that is not configured is skipped, so a removed machine does not come back.
- A line in `Erased` (a scope and a purpose) is skipped in every generation, with its marks.

**Check a backup** by reading it with the recovery key as the only recipient, and the public keys of the makers in `FormerMakers`: `uncovered` says that a data key in the file has no wrap for the recovery key. It cannot see a data key that has no line at all.

## Export

`Export(ctx, items, w, options)` writes the file of the block's items under `KeyPrefix`. It writes to temporary files, checks the result with `Read`, and only then copies it to `w`. On any failure before that, `w` gets nothing; when the copy to `w` itself fails, what `w` has is not a file, and `Read` refuses it. The temporary files take about twice the size of the file, mode 0600, and are removed at the end; a process that is killed leaves them.

The header needs a public key for each label that a wrap names, as recipient or as maker, removed ones included: give them in `Keys` (and `Require`). The items hold labels only.

An item under `wrap2/` or `mark2/` that is not what the block writes there (another key form, a value that does not decode or does not match its key) is left out and counted (`Skipped.NoWrap`). An item under `mark2/` that does not decode counts as a mark, as the block reads it.

| Reason | When |
| --- | --- |
| `nothing` | there is no wrap to write |
| `first_form` | there are items under `wrap/`; with `SkipFirstForm` they are left out |
| `unknown_label` | a wrap names a label with no key in `Keys` or `Require` |
| `uncovered` | a data key lacks a wrap for a key of `Require` |
| `export` | the store gives no snapshot, and `NoChanges` or `Require` is missing |
| `changed` | between the two passes something was written over or deleted |
| `limit` | more than `Limits` takes |
| `store` | a store call failed |

### The copy beside a running host

Where the store gives a snapshot export (`store/memory`, `store/postgres`, `store/rqlite`), the file is the store at one moment. Keys made after it are not in it.

Where it does not (`store/dynamodb`, whose export is an `INTERVAL`; a handler that serves no `Export`), or where the caller sets `Pages`, the items are read twice through `Query`, and the second pass reads the wraps and then the marks. Every item of the first pass must be in the second with the same version and value; new items are taken in. For this the caller sets:

- `NoChanges`: no `Erase`, `Rewrap` or `MarkCompromised` runs meanwhile. A host pauses its `Rewrap` timer.
- `Require`: the recipients that every data key must have a wrap for, as a recovery key.

So every item of the first pass was there at the moment between the passes, and the file is a state that existed, plus later keys. It finds a broken promise of `NoChanges`, and the one write over a wrap that a call makes by itself (a `Mac` of a number that the caller names, over an untrusted wrap). **It does not find** a change after the second pass has read the item, as no copy does (give erased lines to `Erased`), or a new key that was read in part, for a recipient that `Require` does not name (a `Rewrap` mends it).

### The rights of the job

The job reads only and needs no key of any kind. The store port has no rights of its own for each call, so the job runs the driver itself with a login of its own at the engine:

- `store/dynamodb`: `dynamodb:Query` on the table. It can read the whole table.
- `store/postgres`: connect, `USAGE` on the schema, `SELECT` on the tables of the items and entries.
- `store/rqlite`: its `Export` writes (it copies into tables and drops them), so a job that may only read sets `Pages`.
- `store/memory`, or any driver behind a socket of a host: who reaches the socket has every call.

## What the file does not hold

- Values, envelopes and anything sealed: they are the host's.
- Wraps of the first form, data keys under the root, signing keys and wrapped signing pairs.
- The counters of the seal limit, which start at zero after an import.
- What was made after the copy.

All wraps and the names of all scopes are in it: keep it inside a sealed file. Alone it opens nothing. With a recipient's private key, or the use of it, it opens every data key in it, also erased ones, until the file is destroyed. The sum finds damage, not a change by somebody who can write the file: record the sum outside the file and give it as `Expect.Sum`.

## After an import (not built yet)

What a host does once an import exists, and what it should already know when it plans its backups:

- **Stop the services first**, and update every instance before the first import.
- **To open with the recovery key alone:** run the block with it as the wrapping key, with the old main key's public key in `FormerMakers`. Set `FormerMakers` before the first call. `Rewrap` then writes wraps for a new main key.
- **What was lost since the copy stays lost**, and before the first seal the host acts:

| Lost | What happens | What the host does |
| --- | --- | --- |
| a data key, sealed values | they do not open; nothing wrong opens | keeps the highest number used in its own records, and sets `ScopeMinGeneration` to it, so `Seal` refuses until a `Rotate` |
| a data key of `Mac` | **no error:** the number is made again and the hash differs | uses `existing` where a hash must not start again; raising the floor also changes hashes from then on |
| a number that the caller names (a month) | made again, silently | uses `existing` for old periods; there is no floor for it. For a period still running only the host's records say whether a key was there |
| counters | the seal limit starts at zero | rotates each seal purpose once |
| a mark | that generation can be current again | sets a floor above it, or marks it again |
| an erase | the file brings the key back | gives the line in `Erased`. It skips every generation, also of a scope made again: use a new id for a new tenant. Ages out old files |

Nothing forces these steps.
