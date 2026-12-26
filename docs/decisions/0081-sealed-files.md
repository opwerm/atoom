# 0081. Sealed files

Status: proposed, 2026-12-26. Nothing of it is built. It is about a form of a file and a library that reads and writes it. It adds nothing to a contract.

## Context

Some files must be unreadable for whoever holds the store: the originals of an archive, a database dump, the regular copy of a service's own data. Three users ask for this, and today they would each make a form of their own.

What they need:

- **A key for each file,** so that one leaked key opens one file, and a deletion can be the end of it (what that takes is in section 4).
- **The key is sealed for a list of recovery public keys** (required) and for a running key service (optional). A key service that is lost cannot open its own backup, so its own copy is sealed for recovery keys only.
- **A writer needs public keys only.** A program that makes a dump at night cannot read the older ones.
- **Reading from the middle,** for large files over a network.
- **New recovery keys without writing the content again.** An archive has very many files, most of them small, and its store may lock objects for a time.
- **A restore with the recovery key alone,** practised, without the service, its database or its names.

The [seal block](../../blocks/seal/docs/seal-block.md) does not fit: it takes values up to 1 MiB, in one piece, and always needs the running service.

## Decision

### 1. The form is `age`, with a recipient of our own

**A sealed file is an [age](https://age-encryption.org/v1) v1 file.** age is a public, small and stable form with implementations in several languages. It has a random key for each file, a header that carries this key for each recipient, and a body in pieces of 64 KiB, each bound to its place and to being the last.

Tried on 2026-12-26, twice and apart from each other, with its Go library `filippo.io/age` v1.4.0 (BSD-3-Clause) and a recipient for ECDH P-384 written for the test:

| Question | Result |
| --- | --- |
| Reading from the middle | yes (`DecryptReaderAt`), with the recovery key alone |
| A header apart from the body | yes: read alone, and a **new** header with a new recovery key opened the unchanged file |
| The header of another file beside it, a wrong id, one changed bit | refused |
| Another **whole** file under this name | not noticed by age alone; noticed with the id in the header (section 3) |
| A file cut short, also exactly between two pieces | refused by offset at once; as a stream only **at the end**, after the plain bytes before it were handed out |
| Overhead | about 300 octets for an empty file with one P-384 recipient, about 200 more for a second (longer names add to it), 16 for each 64 KiB |
| Speed on a PC, one core | about 1,300 MiB/s; a new header for two recipients in 1.3 ms. Not measured on a small board |

### 2. The recipients

age allows other kinds of recipients. **Two are ours. Both bind the sealed key to the id of the file,** and both name their version.

- **`recovery`:** ECDH on P-384 with a one-time key, HKDF-SHA384, AES-256-GCM. The recipient is named by the RFC 7638 thumbprint of its public key, the way the seal block names its recipients. The private key may be on a card.
- **`service`:** the file key as an envelope of the seal block (`Seal` and `Open`), with the purpose and scope the host names, and an address of two parts: the name of this form and the id of the file.

age's own post-quantum recipient can take the place of `recovery`. It does not bind to the id: there only the id in the header protects, through age's check of the header.

**The two kinds of recovery key do not mix in one file.** age refuses it (tried), because the weaker one would decide. So a file has P-384 recovery keys or post-quantum ones. The `service` recipient goes with both: what the store sees of it is symmetric. That holds as long as the wraps of its data key are not in the same hands as the files, and the page says so. A newer header is made by our library, not by age, so the library refuses the mix there too.

**A file with no recovery key is refused,** by the writer and by the check of a stored file.

What a change of keys asks of the files:

| Change | The files |
| --- | --- |
| a new wrapping key of the service, or a new machine | nothing: `Rewrap` of the seal block does it |
| `Rotate` of the service's data key | nothing: old files open under the old generation |
| a new recovery key | new headers (section 4) |
| `MarkCompromised` of the data key | the files of that generation are sealed again, content too: a newer header takes nothing away |
| a recovery key that somebody else has | the same, for every file with that key |
| `Erase` of the scope | the service opens none of them again; the recovery keys still do |

### 3. The id, and what lies inside

**The host gives each file an id: an opaque text, at most 255 octets.** **Random is recommended, made once for each sealing,** also as the name of the object; the host finds the file by a hash in its own list. It must not be a plain hash of the content or a path, because it can be read by whoever holds the store.

- **The trap of a name made from the content,** also with a keyed hash: the same content sealed again gives other octets under the same name. An upload whose answer was lost then looks like a damaged object, and a file that comes back does not match what the host wrote down.
- The id stands in the header in a stanza of its own. age's own check of the header covers it, and every age program skips a stanza it does not know, so the file stays readable for them.
- The reader is told which id it expects, and compares before it opens a key. So another whole file under this name is refused.

**Encrypted with the content are two short blocks,** so a restore needs no database for them:

| Where | What | Why there |
| --- | --- | --- |
| in front | the version of this form, and a few fields of the host (a name, a type, a time), with their length in the first octets | known before the content |
| at the end, of a fixed length | the size and the SHA-256 of the content | known only when the content has passed: a dump comes as a stream, and a second pass would need a readable copy on a disk |

The library hides both: a host counts only in octets of the content. A reader by offset reads the end first in any case. A plain age program gives the two blocks out with the content.

**A host that breaks off between the upload and its own database row** has two ways to know the object again:

- It writes down the name, the size and the SHA-256 of the sealed octets **before** the upload, and compares afterwards. This needs no key, so a writer that has public keys only can do it.
- It opens the object and checks the two blocks. This needs a key that opens.

### 4. Where the sealed keys are

**The first header is in the file, as age has it. Newer headers may stand beside it, and one object may hold the newer headers of many files.**

| Way | Pro | Contra |
| --- | --- | --- |
| in the file only | one object, nothing to lose | a new recovery key writes every file again |
| beside it only | a few hundred octets to rewrite | a lost small object is a lost file |
| **in the file, and newer ones beside it** | a cheap rewrite; a lost list costs nothing but the rewrite | two places to read |

An entry of a list is the id and a whole header. A list is a new object with a higher number and never overwrites an older one. How files are grouped into lists is the host's choice; the library reads and writes the entries.

**A list adds a key. It does not take one away:** the header in the file still opens with the old one. After a recovery key was lost to somebody else, the files must be sealed again, content and all, and the old objects deleted. 

**An erasure is finished when the file, all its copies and all lists with its entry are gone, and every lock on them has ended.** Until then, whoever has an old copy of the file and a recovery key can open it. So a host that erases writes the lists again without the entry, and deletes the old ones.

A reader takes the newest entry it can open, and then the header in the file. The key from the header of another file is refused before any content: the header in the file is authenticated with the file's own key.

### 5. Rules of the library

- **The end is checked before the content is trusted.** Reading by offset checks the last piece first. A stream hands out pieces before its end is known, so the call says so, and gives the result "complete" only after the last piece. A restore writes to a temporary place and renames after that.
- **Writing needs public keys** (and the seal block, when the service is a recipient). It never needs a private one.
- **Every written and every opened file is a call to the key service,** when the service is a recipient. `Open` takes up to 64 keys in one call, `Seal` takes one. The speed on a small board is measured before a host converts an archive; if it is too slow, a `Seal` for many values is an addition to the seal contract.
- **The writer says how long the header is,** and the size of the sealed file before it is written, from the size of the content and the recipients. The length of the header differs with the recipients, and a host that computes the size of an object or the place of a piece needs it.
- **A range is one request to the store.** age reads each piece of 64 KiB by itself, which would be 1,600 requests for 100 MiB. The library says which sealed octets a range of the content needs, and opens them as they arrive from one stream.
- **A host may give the header and the sealed size from its own list,** and keep a file open for several reads. Then opening a file costs one small read, of the last piece, and one call to the key service when it is used; each range after that is one request.
- **A copy is a copy of the sealed octets,** never a second sealing. Two stores can then be compared without a key. An export in another shape, such as a bundle (below), is not a copy in this sense: it is sealed anew, and the host compares by its own list of hashes.
- **The size of a file is not hidden.** Somebody who sees the store sees sizes, times and ids.
- **Who wrote a file is NOT proven.** Public keys are enough to write one, so whoever may write to the store can put a new false file there, or a whole false backup, and it opens. The id does not help against that. A host compares with what it keeps elsewhere: the hash in its database, or a signed list. A restore without the database needs such a list, and so does a dump of the database itself. The list is the host's; this form does not have one.
- **Hardening:** a program that opens file keys of others holds opened keys ([0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)).

### 6. Bundles of small files

Some stores bill a least size and a least time for each object, so many small files are cheaper as one. **For this form a bundle is one file:** one id, one key, one content. Nothing in the form changes. What a host accepts with it:

- **One key opens the whole bundle.** The rule of a key for each file holds for the bundle, not for what is in it.
- **Erasing one file means a new bundle** without it, made from the host's own store, and then the end of the old one as in section 4: the object, its copies and its list entries. A store that bills a least time bills the old one to the end of it.
- **One file can be read alone:** the table comes first, and the reader by offset takes the place from there.

**The table is the host's.** It is best an ordinary form, for example a tar file whose first entry is the table, so that a restore with the recovery key, a plain age program and tar works without the host's own program. The library gets such a table when a second host needs one.

### 7. What is delivered

- A Go library, with the writer, the reader by offset and as a stream, the two recipients, and the making of a new header.
- A small program for the rehearsal: open one file or a folder with the recovery key alone, and say which files do not open.
- The form on one page, and test vectors that are never edited ([0079](0079-the-key-and-seal-contracts-do-not-break.md)): a file with both recipients, one with a post-quantum recovery key, a list with a newer header, one whose end block lies across two pieces, and files that must be refused.

It does not keep a catalogue, choose names, talk to a store or delete. Those stay with the host. A layer that seals files behind the `blob` port is [0082](0082-encryption-that-a-host-does-not-notice.md).

## Consequences

- Three users share one form and one way to restore. A file with a recovery key can also be read by any age program that gets a plugin for the recipient.
- atoom gets a new dependency, `filippo.io/age`, in this library only.
- The same content sealed twice gives different octets. A host that wants to store it once looks for its hash in its own list before it writes.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| A form of our own | everything as we want it, the id in every piece | a body in pieces is easy to get wrong, and nobody else could read it |
| age with its own recipients only | no code for recipients | no P-384, so no key on the cards in use here, no key service, and no binding to the id |
| One master key and the hash of the content | the same file gives the same octets | one key opens everything, and one file cannot be erased by deleting its key |
| A larger limit in the seal block | one contract | the content would travel through the key service, and a restore would need it |

## Open

- **The key of an age file has 128 bits.** That is the form's choice, and enough against today's attacks. The rest of atoom uses 256. To be accepted or not.
- **Computers of the future:** P-384 does not hold against a large quantum computer, and stored files wait for one. age has a recipient that holds (`mlkem768x25519`): about 1.5 KB more for each key in each file, which counts when files are small, and the cards in use here cannot hold its key. The two kinds do not mix in one file (section 2), so the choice is one kind for all recovery keys of a host. **Proposed: the library takes either, and each host chooses.** A host whose recovery keys are not on a card, and whose store is with somebody else, has a reason for the second kind from the start: files sealed before a change can be copied today and opened later.
- **A range without reading the last piece first.** It would save one request for a file that is read once. The age library always reads it, so this needs our own code that opens pieces. The host would then rely on the size it wrote down. Proposed: not at first; measured with a real store.
- Not tried yet: a range from one stream, a program in Rust, files of several GB, a real store in the cloud, a recovery key on a card, and the speed on a small board.
