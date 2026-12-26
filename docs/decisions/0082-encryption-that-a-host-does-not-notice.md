# 0082. Encryption that a host does not notice

Status: proposed, 2026-12-26. Design only; nothing is built or measured. It uses the form of [0081](0081-sealed-files.md) and changes no contract that [0079](0079-the-key-and-seal-contracts-do-not-break.md) promises.

## Context

A host that writes files or items would like them sealed without code of its own: it calls the same port, and what reaches the disk or the cloud is unreadable there. The keys may come from a software key, a card, a cloud key service or a key service at home, and the host should not see which.

## Short answer

| Data | Answer |
| --- | --- |
| **Files** (`blob`) | Yes: a layer that is a `blob` port on both sides and writes sealed files of 0081. No change of the port but one new refusal word. |
| **Large files, reading from the middle, deleting** | Not with the port of today. It has no such calls, sealed or not (section 3). |
| **Items** (`store`) | Possible, not now. Every product that stores secrets seals its own fields already. |
| **The export of a store** | One sealed file of 0081, made below any sealing, with the wraps in it. |

## 1. Where the keys come from

The layers above never name a provider: they call the `SealService` contract, or need recovery public keys only. Behind it are three forms, and **no one of them is right for every program.**

| Form | Calls for each file | What somebody who takes over the program can carry away |
| --- | --- | --- |
| **own block:** a seal block in the program's process, over a key driver | none; one key agreement for each data key every 15 minutes | the data keys, and with them everything sealed under them, also later. With a software key the wrapping key too; a card or KMS keeps that one |
| **key service:** `SealService` over the network | one to write, one to read; `Open` takes up to 64 | the values and file keys he has opened while he is there. The rest stays closed once he is out |
| **recovery public keys only** | none | nothing that opens a file |

**Two questions choose:**

1. May a copied key open everything, also years later?
2. Must the program go on while the key service is away?

| The program | Form |
| --- | --- |
| needs values for each request, and they live a short time | own block |
| keeps files for years, or data that cannot be made worthless | key service |
| shares data with other programs that have other rights | key service |
| only writes, and must never open | recovery public keys, or a key service that allows it `Seal` alone. An own block cannot do this: its data key opens what it seals |

When the two questions pull in different directions, the owner of the program decides. The speed of the key service with very many small files is not measured; it is measured before a host chooses it for them.

**A key service is one place to protect well, not a place without this risk.** It is a seal block too, and holds the opened data keys of all its clients: who takes it over can open everything it serves.

It also does not stop an attacker who is inside a program: until he is noticed and the program's right is taken away, he can ask for every value it may open.

### An own block whose key a key service locks

The program keeps a software wrapping key, sealed as one value by the key service, and opens it at each start. After that it does not need the service.

- **The sealed key lies beside the program's own wraps,** and in the same backup. Neither is of use without the other.
- **The recovery key is a recipient of the program's own block.** Otherwise a restore also needs the store of the key service.
- **Making the first key is a step of its own,** never part of a start. Replacing it is an administrator's step.
- **At a start, service away or locked:** the program waits, is not ready, asks again, and raises an alert. It never makes a new key. **A refusal is not "away":** the program stops and says so.
- **It compares the opened key with the public key in its settings,** so an older value put back is noticed.
- **Missing in atoom:** `key/software` reads its keys from files in a directory only. It needs a way to take opened octets from the host, without a file.

## 2. Files: a sealing layer over `blob`

```text
host -> blob port -> [sealing layer] -> blob port -> copies -> drivers (fs, s3)
                          |
                          +-> seal block, recovery public keys
```

**The layer is above the copies.** A file is sealed once, and every place holds the same octets. A copy can be compared and repaired without a key.

| Question | Answer |
| --- | --- |
| **`Create` again after a lost answer** | As with a driver that does not seal: the second call is `already_exists`, because the first object is there. The new sealed octets are thrown away. A caller that wants to know whether the object is its own compares the entity tag, as today. Below the layer nobody repeats a write by sealing again: a repeat sends the same octets. |
| **The entity tag** | The port says: the same bytes give the same tag. Sealed octets differ each time, so **the layer gives the tag of the plain bytes** (SHA-384) and never passes on the tag from below. This tag goes to the host only. |
| **`Put` of a pointer** | The layer reads the pointer, opens it, compares the plain tag with `if_match`, and replaces it below under the tag from below. The compare and the replace stay one step, because the lower condition fails when anybody came between. It costs one more read. `blob/s3` does the same today. |
| **Are pointers sealed?** | **Yes, unless the host names one as plain.** A pointer that others must read without a key, such as a public checkpoint, is named. An object that should be sealed and is not is refused, or anybody who can write to the store could plant one. |
| **An older pointer put back** | Not noticed, sealed or not. Whoever can write to the store can put back an old copy. A host that needs this keeps a number elsewhere. |
| **Sizes** | `List` gives paths and no sizes, and `Get` gives whole objects, so nothing in the port shows the sealed size. The limit of a driver (64 MiB by default) counts the sealed octets; the layer states its own limit, a little lower. |
| **Names** | Paths stay readable: `List` by prefix needs them. A host puts nothing private in a path. |
| **The id of the file** (0081, section 3) | The SHA-256 of a store name the host gives and the path. An object moved to another path does not open. 0081 warns against ids that say something to whoever holds the store; here the path stands beside it anyway. |
| **A file that does not open** | `permission_denied` / `open`, one answer for every cause, as the seal block gives. The word is new for this port. It must not look like `absent`, or a host would write it again. A key service that is away is `unavailable` / `engine`. |
| **Very small files** | About 2.7 KB more for each file with one recovery pair and the service, 5 KB with two. Many tiny files are better packed by the host. |

**How it is proven:** the kit of the `blob` port runs against the layer over `fs` and over the S3 stand-in, unchanged. That is what "does not notice" means. Beside it: no octet of the content is found below, and every object opens with the recovery key alone.

## 3. What the port of today cannot do

`blob` was made for a log of small objects. It has **no delete, no reading by offset, no stream and no size.** A layer cannot add them. So a file archive (several stores, copies, repair, reading a part, deletion) does not fit behind it, with or without sealing.

- **First:** the library of 0081 alone. A file archive uses it directly. Nothing here has to wait for a port.
- **Later:** when atoom gets a contract for large files, it has those calls, and the sealing layer is made for that contract from the start. The table above holds for it too, with two additions: a size in the contract is the size of the content, and a deletion follows 0081 (all copies, all lists).
- **Not proposed:** the layer over today's `blob` before a host asks for it. Its one user is an audit log, which is written so that others can check it.

## 4. Items: a sealing layer over `store`

It would seal the value of each item with the seal block, bound to the store's name and the item's key. age does not fit: a header for each small value would be larger than the value.

| Stays readable | Why |
| --- | --- |
| keys | they are listed by prefix |
| index entries | they are looked up by value |
| expiry, version, counters | the engine works with them |

What it can do: conditions compare versions and never values, so `Transact` works unchanged. What does not go unnoticed:

- **`Restore`** answers `SAME` when the engine holds exactly this item. A value sealed again is another value, so a repeated restore would say `TAKEN`. Restore and export must go **below** the layer.
- **An old value put back** under the same key opens. The version cannot be bound in: the driver gives it after the sealing.
- **Limits** shrink a little: 34 octets for each value.
- **Every read** is an `Open`. With the block in the process that is cheap; over a network it is not.

**Proposed: do not build it now.** The products that keep secrets in a store seal the fields themselves, through the seal block or the `sealed` kinds of the [state block](../../blocks/state/docs/state-block.md), and they know which fields must stay readable. A layer that seals everything would seal those twice, or suggest that keys and indexes are hidden too. It is worth building for a program that seals nothing today and cannot be changed. None is known.

## 5. The export of a store

**One sealed file of 0081, for the recovery keys, made from what the store holds:** items as they are, sealed values unopened, **and the wraps of the data keys with them.** So the program that makes the copy opens nothing.

A restore needs two steps with the recovery key: open the file, then open the values. The second works only when the recovery key is also a **recipient of the seal block,** so that a wrap for it lies among the items ([0059](0059-a-data-key-under-a-root-may-also-be-wrapped-for-a-recovery-recipient.md) has this for a root). A host that forgets this has a copy that nobody can read once its key service is lost, so the rehearsal opens one value and not only the file.

**The recovery key and the wraps.** The recovery key of a sealed file is a pair, ML-KEM-1024 with P-384 (0081, section 2). The recipients of the seal block are P-384 keys. A key of a pair is used for nothing else, so **today a restore needs two recovery keys:** the pair for the file, and a P-384 key as a recipient of the seal block. Losing the first loses the whole export; losing the second loses the sealed values in it. They are kept and rehearsed together.

The export itself is safe against a later quantum computer, because the wraps lie inside the file. The wraps in the running store are not: whoever copied that store has P-384 only.

The other way is an export with the values opened: one key is enough, but the program that makes the copy then reads every secret. It is not proposed.

### Proposed: a second form of the wrap in the seal block, for a pair

It removes the second key and closes the gap in the running store. The envelope of a sealed value does not change, and no value is sealed again: only the wraps of the data keys are.

| | Today | With the pair |
| --- | --- | --- |
| The wrap of a data key | ECDH-ES on P-384, HKDF-SHA384, AES key wrap | HPKE with the pair of 0081, the same bound context (domain, installation, scope, purpose, generation, recipient) as `info` |
| Size of one wrap | about 0.2 KB | about 1.8 KB, for each recipient and each generation |
| What the key port gives | one `Ecdh` | the same one `Ecdh`, for the P-384 half |
| The other half | none | 64 octets the host gives at the start, never in the store it opens |
| Recipient label | RFC 7638 thumbprint of the EC key | a hash of the whole public key |

**What changes:** the stored message gets a field for the form, and an unknown form is refused; a new Go option names recipients of the pair, beside the one for P-384, so a host that does not want the pair changes nothing; the block's page, [0040](0040-one-wrap-method-for-the-seal-block.md) ("one wrap method") and [0059](0059-a-data-key-under-a-root-may-also-be-wrapped-for-a-recovery-recipient.md). `Rewrap` moves an installation from one form to the other. The calls of the contract stay as they are.

**What must come first:**

1. A record of its own, because it replaces a part of 0040.
2. The choice of each host where the ML-KEM half lies. A half beside the wraps gives nothing.
3. The same test vectors for the pair as in 0081.
4. For a new installation, before its first real data: it then never has a wrap of the old form.

**Released products use the seal block, so the pair is a second form beside the old one, never a replacement.** Four conditions hold for it:

1. What is sealed today opens for ever.
2. The old form stays writable too. A host whose wrapping key is in a cloud key service may never want the pair.
3. Each host turns the pair on. The default is off, and a new release alone changes nothing.
4. Two neighbouring releases work on one store, also after a step back: first a release that reads the new form everywhere, then writing it.

**How they are met.** The pair is a recipient of its own, with a label of its own, beside the P-384 recipient of the same instance:

- **The same store path and the same message.** The label has the shape of today's, so the wrap lies where a block of today looks. The new fields are unknown to it, and the message still decodes. That matters: a block of today skips an item that it cannot read, would see no key at all, and would make a second data key for the same generation.
- **Both wraps are written while both releases may run.** A block of today opens its own P-384 wrap, and sees the other as a wrap for somebody else.
- **A data key with a pair wrap only** is refused by a block of today, which says that it has no wrap for this instance. It does not make another key. But it stops sealing, so the P-384 wrap goes only when nobody will step back.
- **The identity of a wrap** is the ephemeral P-384 key today. For the pair it is the whole sealed key of the pair, which is as fresh for every wrap.
- **`Rewrap` that removes unlisted recipients** is not run by an old release while the pair is on: it does not know the pair and would remove its wraps.

**The gain comes late, and the page must say so.** As long as a P-384 wrap of a data key exists, or a copy of the store from that time, that key has P-384 only. A host gets the protection for keys made after it stopped writing the old form. A host that does not allow `Rewrap` keeps the old wraps of its old keys.

**How it is proven:** the last release and the new one run on one store, in both orders, with the pair off, on, and off again. The traps above were found by reading the code; nothing is built.

**While the draft of the pair is not final,** a wrap may use it with less care than a file: a change of the form costs one `Rewrap`, as long as the installation runs. A wrap inside an old export stays in the old form.

## 6. Moving from one provider to another

| From, to | What happens | The files |
| --- | --- | --- |
| **the same seal block, another key** (a software key today, a card or KMS tomorrow) | the new public key becomes a second recipient; `Rewrap`; the new instance starts; the old recipient is removed; `Rotate` | nothing |
| **the software key itself is kept, but locked by a key service** (section 1) | its octets are sealed once as a value and opened at each start | nothing |
| **a key service changes its own key** (software today, a card tomorrow) | it is a seal block too, so this is the first row, inside the service | nothing |
| **from the host's own seal block to a key service with data keys of its own** | the data keys do not move. New headers, made with the recovery key or while both providers run (0081, section 4) | the content is not touched |
| **values sealed by the seal block, to such a service** | opened with the old and sealed with the new, or both kept until the old ones have expired | every value |

**A move does not repair a leak.** Whoever copied the old software key and an old wrap can still open what was sealed before. If the old key lay somewhere in the clear, the content is sealed again after the move.

**A program that will have its own block can begin today** with a software key: the provider changes later without touching a file. A program that will use a key service is better off waiting for it, or it pays for new headers once. The names that go into the sealed data (installation, scope, purpose, domain, the order of an address) can never change, so they are chosen for the final place at the start.

A trap to avoid: the software driver makes a **new** key when its file is missing. A host whose key should be there must refuse to start then.

## Order of work, when it is wanted

1. The library of 0081. Everything else needs it.
2. The export of a store as a sealed file: small, and useful at once.
3. The sealing layer, together with a contract for large files.
4. The layer over `store` only when a program asks for it.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| Encryption in each driver | no extra layer | key code in every driver, and copies in two stores would be sealed twice, each different |
| Encryption by the store (S3 with KMS) | no work | the store's owner can read; nothing for a disk at home. It can be used beside this |
| A key made from the content, so that the same file gives the same octets | a repeated `Create` compares below | whoever guesses a content can prove that it is there |
| Sealing below the copies, once for each store | each store has its own keys | copies cannot be compared, and each read or repair needs keys |

## Open

- Whether the layer may run with the key service away, for writing only. A writer with recovery public keys alone could go on, and the service's header would be added later in a list. Useful for backups; it makes "sealed for the service" a promise for later.
- The speed on a small board, for the first two forms of section 1.
