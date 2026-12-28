# atoom-unseal

Opens [sealed files](../../sealedfile/README.md) with a recovery key and nothing else: no service, no database, not the program that wrote them ([record 0081](../../docs/decisions/0081-sealed-files.md)). It is for the rehearsal of a restore, and for the day when a restore is needed. **A draft, like the form of the files.** Linux only, amd64 and arm64.

```sh
# A rehearsal: open every file below a directory to its end, and say which do not open. Nothing is written.
atoom-unseal open --pair recovery.age /mnt/backup

# A restore: the same, and write the content.
atoom-unseal open --pair recovery.age --to /srv/restored /mnt/backup
```

```text
The pair k5v2...
ok       "2026-12-26.age" id "\x1f...", 48213344 octets, {"name":"dump.tar"}
FAILED   "2026-12-27.age" sealedfile: no key for this file
1 opened, 1 FAILED, 0 skipped
```

| Exit | |
| --- | --- |
| 0 | every sealed file opened, to its last line, and at least one was there |
| 1 | a file did not open, the run was stopped, or there was no sealed file at all |
| 2 | the call or the recovery key is wrong; no file was opened |

- **`skipped`** is a file that is no age file, or a link. Look at them: a damaged file that lost its first octets looks like that.
- **The content gets its name only when it is complete.** It never replaces a file. The name is the one of the sealed file without `.age`. The fields in a file are shown, and choose no path.
- **`--newer LIST`** reads a list of newer headers, for a recovery key that came later. Give the newest first.
- **Who wrote a file is not proven,** and the id is shown, not compared. Compare with a list that is kept elsewhere.

## The recovery key

| Key | Call |
| --- | --- |
| age's own post-quantum kind | `--identity FILE`, the file of `age-keygen -pq`. It may be closed with a passphrase |
| a [pair](../../key/pair/README.md), both halves in one file | `--pair FILE`; it asks for the passphrase |
| a pair, the P-384 half on a YubiKey and the ML-KEM half on paper | `--card SERIAL --paper FILE`, and `--slot` when it is not 89. `--paper -` asks for the paper line by line |

- **`--record FILE`** compares the pair with the public halves that were kept apart: `{"mlkem1024":"<base64>","p384":"<base64>","version":1}`. Without it, compare the name of the pair on the screen.
- **The card** must prove that it made the key itself, with the PIN and a touch for each use. The PIN is asked for once, each file needs a touch. A wrong PIN is sent once and never again by itself. Nothing on a card is changed.
- **A card that does not answer ends the run.** It is not counted as a file that does not open.
- **Memory:** the program closes itself to dumps and debuggers, and refuses to run where its memory can be swapped to a disk ([record 0055](../../docs/decisions/0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)). In an emergency `--allow-swap` accepts that.

### The pair file

One [age](https://age-encryption.org/v1) file, binary, at most 8 KiB, with one passphrase and nothing else that opens it. Inside is one JSON object in canonical form ([RFC 8785](https://www.rfc-editor.org/rfc/rfc8785)), with no line end and these five members:

| Member | |
| --- | --- |
| `version` | `1` |
| `mlkem1024_seed` | 64 octets, base64: the seed of FIPS 203, `d` and `z` |
| `p384_private` | 48 octets, base64: the private key, big-endian |
| `mlkem1024`, `p384` | the public halves, base64: 1,568 octets, and the point in 97. A file whose public halves are not those of its private ones is refused |

### The paper

The ML-KEM half, written by hand:

```text
example recovery paper, version 1
key: A
public half: c7b8fa0a

1  0008 20C2 0A1G ....
...
8  ....
```

- **The first line** is a name, then `recovery paper, version 1`. The name is under the check digits.
- **The public half** is the beginning of the SHA-256 of the public ML-KEM key, 8 hexadecimal characters.
- **Each of the 8 lines** holds 8 octets of the seed in 16 characters of Crockford's base32: one zero bit, the 64 bits, and 15 bits of check. The check is the beginning of the SHA-256 over the name, ` recovery paper v1`, the number of the line as one octet, and the 8 octets.
- **Reading is lenient where it is safe:** blanks and hyphens do not count, lower case is upper case, `O` is `0`, `I` and `L` are `1`. A line that is wrong is asked for again.
- An error in lines 5 to 8 that passes the check digits is not found. It does not stop a file from being opened.

## With a plain age program

`age` opens a pair with this program as its plugin. It looks for it under the name `age-plugin-atoom`:

```sh
ln -s /usr/bin/atoom-unseal ~/.local/bin/age-plugin-atoom   # in a directory of PATH; the package makes no such link

atoom-unseal identity --pair recovery.age > /dev/shm/identity   # THE LINE IS THE KEY: a place in memory, for this one restore
age -d -i /dev/shm/identity -o plain file.age && tail -n +2 plain | head -c -91 > content
rm /dev/shm/identity
```

- With `--card` and `--paper` the line holds the ML-KEM half and names the card. The P-384 half stays on the card, and `age` asks for the PIN.
- The plugin opens files and does not write them. A file that `age` itself seals for a pair would have no id and no last line.
- [Around the content](../../sealedfile/docs/README.md#what-is-encrypted) stand a first and a last line. The page also says why `age` must not stand in a pipe.

**Keep the program beside every recovery key,** as an executable and as source, with a file that it opens.

## On a small board with a real card

Measured on 2026-12-27 by `TestRealCardOpens`, in the hardware run that is started by hand: an arm64 board with four cores, and a YubiKey 5A with firmware 5.8.0.

| What | Median | Slowest |
| --- | --- | --- |
| Open a small sealed file, the P-384 half in the card, 20 times | 147 ms | 150 ms |
| The same with both halves in software | 5.1 ms | 6.7 ms |

- The code of `open` also opened 20 files in one run with one PIN.
- 128 MiB, sealed and opened at the same time in memory, took 1.6 s (81 MiB/s).
- The key of this test asked for no touch, and the test gave the program its card and its key.

**Tried on 2026-12-28 with `--card` and `--paper`,** a YubiKey of firmware 5.8.0 and the same kind of board: with the card, the PIN, the paper and a touch for each file, two files opened, with the SHA-256 of the originals, and each was written only after its touch. Without the touch the program ended with status 1, said "touch", and left no file.
