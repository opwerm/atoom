# The sealed file, on one page

The form `atoom-sealed-file-v1` of [record 0081](../../docs/decisions/0081-sealed-files.md). **Draft: nothing is released, and the form can still change.**

A sealed file is an [age](https://age-encryption.org/v1) v1 file. This page says what is ours in it: three kinds of lines in the header, two lines of text around the content, and the list of newer headers.

## The header

| Stanza | Arguments | Body |
| --- | --- | --- |
| `atoom.id/file-v1` | the id of the file, base64 without padding | empty |
| `atoom.id/pair-v1` | the label of the pair, 52 characters | the encapsulated key (1,665 octets), then the sealed file key (32) |
| `atoom.id/service-v1` | the purpose and the scope of the seal block; an empty scope is `-` | the envelope of the seal block |

- **One stanza of the id,** always the first. **The id** is 1 to 255 octets, chosen by the host, and readable by everybody who has the file. Random is best.
- **A pair** is sealed as [`atoom-key-pair-v1`](../../key/pair/docs/README.md). Its binding is `atoom.id/pair-v1`, one zero octet, and the id.
- **A service** seals the 16 octets of the file key with an address of two parts: `atoom.id/file-v1` and the id.
- age's own post-quantum kind, `mlkem768x25519`, may stand beside them. Every stanza of ours has age's label `postquantum`, so age refuses X25519 in the same file.
- **At least one recipient is a recovery key:** a pair, or age's own post-quantum kind. A file for a service alone is not written, and the check of a stored file reports it.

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
age -d -i recovery.txt file.age | tail -n +2 | head -c -91 > content
```

The last line then says what `sha256sum content` must print. With a pair, `age` needs the plugin; with age's own kind it needs nothing.

## Newer headers

A new recovery key needs a new header, not a new file. Newer headers stand in lists, one object for many files:

```text
atoom-sealed-headers-v1
<the id, base64> <the length of the header in octets>
<a whole age header>
...
end <the number of entries>
```

- A list is never changed. A newer one gets a higher number in its name, and the name is the host's.
- A reader takes the newest entry for the id that it can open, and then the header in the file. A header made for another file does not open this one: the header in the file is checked with the same key.
- **A list adds a key and takes none away.** The header in the file still opens with the old one.

## Reading

1. Compare the id in the header with the one that is expected, before any key is asked. Two stanzas of the id, or none, are refused.
2. Open the file key with the first recipient that can. A card that does not answer is an error of its own, not "the wrong key".
3. By offset: read the last piece first, so a file that was cut is refused at once. As a stream: the content is complete only after the last line was read and compared.
4. Refuse an unknown name of the form.

**Who wrote a file is not proven.** Public keys are enough to write one. Compare with something that is kept elsewhere: a hash in the host's database, or a signed list.

## Sizes

The content, 91 octets for the last line, the first line, 16 octets for each piece of 64 KiB, and the header. A header has about 2.5 KB for each pair. The library says the exact size before it writes.
