# 0103. The wraps of a store in a file

Status: accepted, 2027-01-02 (the owner's decision). The reading, the export, the import, its marker, `Abort` and the block's part (point 7) are built. The form and its rules are on [the page of the file](../../blocks/seal/docs/wraps-file.md).

## Context

The [`seal`](../../blocks/seal/README.md) block keeps each data key as wraps in the store, one item for each recipient. Whoever loses the store loses the data keys, and with them everything sealed under them. A copy of the engine's own belongs to that engine, cannot be checked without it, and does not move to another driver. A host wants a copy of the wraps that it can keep, check with no private key and no store, and load into an empty store of any driver, where a recovery key then opens every value.

## Decision

1. **A file of its own form, `atoom.seal.wraps.v1`:** one JSON object on each line: a header with the installation, the domain and the public keys; the marks of compromised generations; the wraps; and an end line with the SHA-256 of what stands before it. Lines are in the byte order of the store keys, so a file of any length is checked as a stream. Only proven wraps are in it. A change of the form takes a new `format` value: an unknown member is refused, so nothing is added to `v1`.
2. **A Go package `blocks/seal/wrapsfile`, in the module of the block.** `Export` writes the file, `Read` checks it. A host compiles it only when it imports it.
3. **A file is handed out only after `Read` has taken it**, under the same limits. No backup is made that cannot be read. An item that `Export` cannot read whole, unknown fields included, refuses the export. What an option leaves out on purpose is counted in the header, and `Read` refuses such a file unless the caller accepts it. Items of the first form and items that cannot be read whole have a count and an option each, because the first is a routine and the second is damage. A store with a data key under the root is refused, with no option to leave it out: the file cannot hold a blob, and a file of the old wraps would look whole.
4. **A copy beside a running host.** Where the store gives a snapshot export, the export reads that. Where it does not, it reads the items twice through `Query`: every item of the first pass must be in the second with the same version and value, else it fails and is run again; new items are taken in. The caller states that no `Erase`, `Rewrap` or `MarkCompromised`, and no `Import` or `Abort`, runs meanwhile, and names the recipients that every data key must have a wrap for. A first pass that reads nothing gives no file, and the marker of an import (point 6) is looked for after the first pass and after all reads: with that statement, no part of an import is taken for the store.
5. **Trust comes from the host's configuration, never from the file.** `Read` is told the installation, the domain, the recipients, the former and the revoked makers, the erased lines and the expected sum. A public key in the file only names a configured key. Nothing is opened, and no private key is needed.
6. **An import goes into an empty store only.** A marker item is written first, then the store is looked at. The marker carries the file's sum: the same file goes on after a stop, another is refused. Beside the marker stands a fence item `<prefix>import/<run>`, made anew with each write of the marker and removed with it, in the same transaction. Every other transaction of `Import` and `Abort` holds the condition that the fence item of its call is there, so a later call stops an earlier one, also one that is still on its way after the marker is gone. The wraps of one data key go in one transaction, which is why a file has at most 99 lines of one data key. Nothing is written that `Read` did not check, and the marker goes only when the store holds exactly what the file gives. `Abort` removes only what equals a line of the file. `Import` asks the caller to state that every instance is stopped. While the marker is there, the block refuses every call that opens, makes, rotates, rewraps, marks or erases a key (point 7).
7. **The block reads the marker at its first contact with the store,** not at its start, so that a host still starts without its store. A host that wants to refuse its start asks for the marker itself. The block remembers "no marker" only after it has found an item, read no marker, found the item still there and read no marker again, or has written an item itself; the import's own items do not count. A write or delete over what is there (a `Rewrap`, an `Erase`, the write over an untrusted wrap) always holds the condition that there is no marker. A first make, a reservation of seals and a mark hold it until the block remembers; after that they read the marker just before and write without it. Every instance is stopped before the store is emptied, also when `Erase` empties it; no call of theirs is still on its way; none is started until `Import` has ended without an error, or `Abort` has.

## Consequences

- All wraps and the names of all scopes are in one file. It should be kept inside a sealed file. Alone it opens nothing; with a recipient's private key, or the use of it, it opens every data key in it, also erased ones, until the file is destroyed. It is wrapped with P-384 only, which a future quantum computer can break.
- The sum finds damage, not a change: who can write the file can compute it again. A host records the sum outside the file and gives it to `Read`.
- Who can write the file can remove lines, put older genuine wraps in, and add or remove marks. A changed wrap does not open and is not used; the call is refused, or goes on under an older generation that opens; only a purpose with `ReplaceUntrusted` writes a new key over it. A removed mark brings a marked key back.
- A maker is trusted because it is a recipient or a former one: whoever uses the recovery key can put a data key of their own into a file, which a recovery host opens and `Rewrap` passes on.
- `Export` and `Read` open nothing, so a wrong installation or domain in the job is not seen. A host rehearses one import with one `Open`.
- What was lost since the copy stays lost, and some of it silently: a keyed hash whose key is made again differs without an error. The page says what a host does after an import, and nothing forces it.
- Releases before the marker ignore it. Every instance is updated before an import, and stopped before the store is emptied: one that was not stopped goes on to open, hash and seal for as long as it runs, from its cache and from the store, and looks for the marker only when it writes. A marker that appears between its read and its write is not seen, which ends the import with `foreign`.
- A transaction that writes or deletes over what is there carries one condition more. A first make on an empty store takes one recipient fewer than before: 99 over DynamoDB, 127 over a driver with the port's 256 operations; a `Rewrap` over DynamoDB takes 99 too. Later a write of a first make, a reservation or a mark costs one read more, and stays a single write where it was one: a condition on the one marker in every transaction would make a store that cancels transactions over the same item refuse instances that write at once.
- Where the store gives no snapshot, a copy costs two reads and temporary space, and a change made after the second pass has read an item is missed, as in any copy.

## Roads not taken

| Road | Why not |
| --- | --- |
| the engine's `Restore` for the import | off until a host turns it on, and it takes no condition, so no marker can fence it |
| the whole import in one transaction | a transaction takes about a hundred items |
| the marker's version as the fence | a version starts at 1 again when an item is made anew, so a late call of an aborted import could pass the condition of the next one |
| keys or members added to `v1` later | unknown members are refused; a new form takes a new `format` |
| a fresh key prefix for each import instead of a marker | older releases would be safe, but it leaves a step by hand in the configuration and the old items behind |
| the block reads the marker at its start | the store would have to answer for a service to start, which it need not today |
| the marker read at every read of a line, instead of remembered | one more read each time, and a race remains |
| writers stopped during an export without a snapshot | an outage at each copy, and a broken promise would not be seen |
| a way to say "this store must not be empty" | another option; a least generation above 1 already refuses seals on an empty store |
| a module of its own for the package | one more module to release, and it needs the block's own rules for names |

## Open

- Recipients beside the host's own kind of key (a card kept offline, a form against quantum computers): a new `format`.
