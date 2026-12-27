# The sealed file, on one page

The form `atoom-sealed-file-v1` of [record 0081](../../docs/decisions/0081-sealed-files.md). **Draft: nothing is released, and the form can still change.**

A sealed file is an [age](https://age-encryption.org/v1) v1 file. This page says what is ours in it: three kinds of lines in the header, two lines of text around the content, and the list of newer headers.

## The header

| Stanza | Arguments | Body |
| --- | --- | --- |
| `atoom.id/file-v1` | the id of the file, base64 without padding | empty |
| `atoom.id/pair-v1` | the label of the pair, 52 characters | the encapsulated key (1,665 octets), then the sealed file key (32) |
| `atoom.id/service-v1` | the purpose and the scope of the seal block; an empty scope is `-` | the envelope of the seal block |

- **One stanza of the id,** always the first. **The id** is 1 to 255 octets, chosen by the host, and readable by everybody who has the file. **Best is a random one, made new for each sealing.** A name made from the content is a trap: the same content sealed again has the same name and another key.
- **A pair** is sealed as [`atoom-key-pair-v1`](../../key/pair/docs/README.md). Its binding is `atoom.id/pair-v1`, one zero octet, and the id.
- **A service** seals the 16 octets of the file key with an address of two parts: `atoom.id/file-v1` and the id.
- age's own post-quantum kind, `mlkem768x25519`, may stand beside them. Every stanza of ours has age's label `postquantum`, so age refuses X25519 in the same file.
- **At least one recipient is a recovery key:** a pair, or age's own post-quantum kind. One is enough, also when it is age's own kind and the only recipient. A file for a service alone is not written, and the check of a stored file reports it.
- **A reader skips a stanza that it does not know,** as age does. So another kind of recipient can come later without a new form.

**Security keys (FIDO)** are no recipient of ours. The plugins for them that age knows are made by others, and a file takes one only when the plugin gives the label `postquantum`. The simpler way needs nothing from this form: the file is sealed for a recovery key, and **the private part of that recovery key** is a small file that the security keys open. Then a writer needs public keys only, and no security key at each backup.

## What is encrypted

```text
atoom-sealed-file-v1 {"name":"dump.sql.zst","time":"2026-12-27T03:00:00Z"}
<the content>
end 00000000000001234567 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
```

- **The first line** has the name of the form, one space, a JSON object of texts, and a line feed. The object holds the few fields that the host wants to have in a restore without its database. It may be `{}`. The line has at most 16,384 octets, and a line feed inside a text is written `\n`, as JSON does.
- **The content** follows as it is.
- **The last line** is always 91 octets: a line feed, `end`, a space, the size of the content in 20 digits, a space, its SHA-256 in lower-case hexadecimal, and a line feed.

**So a restore needs no program of ours to get at the content:**

```sh
age -d -i recovery.txt -o plain file.age &&      # first the whole file, and stop when age refuses it
  tail -n +2 plain | head -c -91 > content &&    # without the first and the last line
  sha256sum content && tail -n 1 plain           # the two sums must be the same
```

- **Do not put `age` in a pipe.** A pipe forgets that `age` refused a damaged file, and what came before the damage looks like a good restore.
- **`plain` is not a restore until `age` has ended without an error.** It holds the pieces before the damage.
- **`head -c -91` needs GNU.** Elsewhere the last line gives the size: `n=$(tail -n 1 plain | cut -d ' ' -f 2 | sed 's/^0*//')`, then `tail -n +2 plain | head -c "$n" > content`.
- With a pair, `age` needs [the plugin](../../programs/unseal/README.md#with-a-plain-age-program); with age's own kind it needs nothing.

## Newer headers

A new recovery key needs a new header, not a new file. Newer headers stand in lists, one object for many files:

```text
atoom-sealed-headers-v1
file <the id, base64> <the length of the header in octets>
<a whole age header>
...
end <the number of entries>
```

- A list is never changed. A newer one gets a higher number in its name, and the name is the host's.
- **A reader tries the entries for the id from the newest to the oldest, and then the header in the file. It goes on when an entry does not open, and also when it opens and its key does not fit this file.** Such an entry belongs to an older sealing under the same id. The key fits when the header in the file is authentic under it. Only when nothing fits is the file refused.
- A list has no greatest number of entries. The library says where each entry begins and how long it is, so a host that writes this down reads one entry and not the list.
- **A list adds a key and takes none away.** The header in the file still opens with the old one.

## Reading

1. Compare the id in the header with the one that is expected, before any key is asked. Two stanzas of the id, or none, are refused.
2. Open the file key with the first recipient that can. A card that does not answer is an error of its own, not "the wrong key".
3. By offset: read the last piece first, so a file that was cut is refused at once. A host that knows the size of the sealed file from its own list may leave this out: each piece is bound to its place, so a wrong size gives an error and never wrong octets. The place of the content also depends on the length of the first line, so such a host keeps that too, and compares its sizes with each other. As a stream: the content is complete only after the last line was read and compared.
4. Refuse an unknown name of the form.

**Who wrote a file is not proven.** Public keys are enough to write one. Compare with something that is kept elsewhere: a hash in the host's database, or a signed list.

## Sizes

The content, 91 octets for the last line, the first line, 16 octets for each piece of 64 KiB, and the header. A header has about 2.5 KB for each pair. A host that knows the size of the content gets the exact size of the sealed file before it writes. **Nobody has to know it:** a stream of unknown length is sealed as it comes, and the library gives the size and the SHA-256 of the content and of the sealed file at the end. With the last two a host checks its copies without a key.
