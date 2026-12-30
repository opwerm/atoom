# 0102. A key in a file that only a passphrase opens

Status: accepted, 2026-12-30 (the owner's decision). When it was written nothing was built or run; what is said about code was read.

## Context

A host wants a software key that it can keep on a disk and back up, and that nobody reads from a copy of the file without a passphrase. Today [`key/software`](../../key/software/README.md) reads keys from readable files, or takes opened keys from the host (`Options.Keys`). Given by the host: library only, in its own process; one key per file; a file is never changed, a new key is a new file; whether two files share a passphrase is the host's matter.

## Decision

1. **A Go package `key/software/lockedfile`**, in the module of the driver, so only a program that imports it links age. It makes or opens a file and returns a `software.Key`, which the host gives to the driver to sign (ES256, ES384, RS256; also ECDH-P384) and then clears.
2. **The file is a binary age file** ([`filippo.io/age`](https://age-encryption.org/v1)) with one scrypt stanza and nothing else. Its content is the PKCS#8 private key in DER, the octets of `Key.Octets`. It is encrypted in memory; the temporary file holds only ciphertext (mode 0600, sync, hard link to the name, as the driver's key files). A file is never replaced.
3. **The caller names the key that it expects.** `Open` needs the `key_id` (the fingerprint of the public key) and the algorithm, kept apart from the file, as with `Options.Keys`. A file swapped for another, or an older one, is refused. The file holds no purpose: the host's settings say which file and `key_id` a purpose has. Whoever can change both is not noticed.
4. **The passphrase** is a byte slice, given once for each call; never an argument of a program or an environment variable. **`Create` and `Open` zero the slice before they return, on every path,** and the doc comment says so. A host that opens two files with one passphrase gives each call a copy.
5. **`Create` wants 15 characters or more** (Unicode code points, valid UTF-8). The bytes are used as they are: another computer must send the same ones.

```go
package lockedfile // atoom.id/key/software/lockedfile

var ErrPassphrase, ErrDamaged, ErrExists error // wrong passphrase (see below), damaged file, the name is taken
var ErrCost, ErrOtherKey, ErrShort error       // scrypt cost out of bounds, another key, passphrase too short
var ErrMemory error                            // added 2026-12-30: the memory lock limit leaves no room for scrypt
var ErrForm, ErrNotSynced error                // added 2026-12-30: control characters or only zeros; written, directory not synced

type Options struct{ LogN, MaxLogN int } // 0 means 18 and 19; both from 18 to 22, LogN <= MaxLogN

func Create(path, algorithm string, passphrase []byte, o Options) (software.Key, error)
func Open(path, algorithm, keyID string, passphrase []byte, o Options) (software.Key, error)
```

### The cost

scrypt takes `N*r*128` bytes; age fixes r=8 and p=1, so one opening of cost `2^n` takes `2^n * 1024` bytes.

| n | 18 | 19 | 20 | 21 | 22 |
| --- | --- | --- | --- | --- | --- |
| memory | 256 MiB | 512 MiB | 1 GiB | 2 GiB | 4 GiB |

- **Written:** 18, which age itself writes. **Read:** 18 to 19 by default, so a small computer is not made to take gigabytes by a file; a host raises `MaxLogN`, at most to 22, the most that plain `age` accepts.
- The cost is read from the header before scrypt runs. Below 18 or above `MaxLogN` is `ErrCost`. A file of more than 4 KiB is `ErrDamaged` before it is parsed.
- No time was measured.

### What age can tell apart (read in v1.4.0, the version of this repository)

| What happened | What age does | Answer |
| --- | --- | --- |
| wrong passphrase | the stanza does not open (`scrypt.go:205-211`) | `ErrPassphrase` |
| salt, cost (within bounds) or stanza body changed | **the same** | `ErrPassphrase` |
| header MAC or payload changed, right passphrase | `bad header MAC` (`age.go:370-374`), or reading fails | `ErrDamaged` |
| no age header, another or a second stanza, a wrong form | refused before or in the stanza (`age.go:251-254`, `scrypt.go:149-186`) | `ErrDamaged` |

So `ErrPassphrase` means "wrong passphrase, **or** a changed salt, cost or stanza"; its text says so. A missing file and an I/O error stay as they are.

## In a hardened process

The package does not harden: the host calls [`harden.Process`](../../common/harden/doc.go) first, as [0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md) asks. One opening allocates the memory above on the Go heap. **With `mlockall` and a finite `RLIMIT_MEMLOCK`, heap growth past the limit ends the process;** no error comes back. Such a host needs the limit unlimited, `CAP_IPC_LOCK`, or room for the process and the opening (two, if the last is not yet collected). On the paths without swap the lock limit does not matter; a memory limit of a cgroup still does.

Added 2026-12-30: before scrypt runs, after the cost is known, `Create` and `Open` answer `ErrMemory` in a process that locks its future memory when the finite lock limit has no room for the step and 128 MiB of heap growth; it is a check, not a promise, and a cgroup limit is not checked.

## What is wiped, and what is not

- **Wiped:** the caller's passphrase slice; the package's own buffers of the key; on an error, everything it would return, except with `ErrNotSynced`, which comes together with the key. The host clears `Key.Octets`.
- **The directory** of the file must not be writable by others: who can write it can remove the file or put another in its place.
- **Parsed keys:** the private keys that Go parses from the octets, in the package and in the driver, are not wiped.
- **Not wiped:** age takes a string and copies it (`scrypt.go:123-128`), so the conversion and age each leave a copy of the passphrase. The HMAC inside scrypt keeps it in padded form. age's derived key, file key and the reader's buffer with the opened private key are not cleared, nor is scrypt's large table. The driver's parsed key lives as long as the driver. The collector frees memory and does not zero it at once.

## Consequences

- A backup is a copy of the file, with the `key_id` kept beside the settings. On another computer the package opens it, or plain `age -d` with the passphrase, which writes **the private key in the open** to where the user sends it. This holds for `MaxLogN` up to 22.
- **No protection against guessing on a copied file:** no lock-out, no delay; only the passphrase and the cost. 15 characters of common words are still weak.
- **No protection against reading the running process** by root or by whoever takes it over, nor against whoever sees the passphrase typed.
- It is a software key. The rules of 0049 for anchor purposes stay: a passphrase does not make a file a key that cannot be copied. A root key set is refused: a passphrase is not the sealing that 0049 and [0083](0083-the-root-of-an-installation-without-a-cloud-key-service.md) ask of it.
- The sentence of the driver's README that it "adds no passphrase" changes when this is built.

## Open

- Whether a socket or the thin main gets this. Not built now.
- Changing a passphrase: with the rule above it is a new file of the same key; no function is proposed.

## How it is tested

- Make, sign through the driver with ES384, verify; open again; same `key_id`.
- A wrong passphrase, each row of the table by changing that octet, a cut file, a longer file: the named error.
- A second `Create` on one name, and two at once: one file, never changed.
- Cost 17 and 20 refused before scrypt runs; 20 opens with `MaxLogN` 20. A short passphrase is refused.
- The passphrase slice is zero after every path. Nothing in the directory, temporary files included, holds the key in the open.
- The plain `age` command opens a file of the package, and the package one of `age`.
- A hardened process opens with an unlimited lock limit; with a small one, what happens is recorded.

## Roads not taken

| Road | Why not |
| --- | --- |
| JWE | its password form is PBKDF2, not memory-hard ([research](../../key/software/docs/research/age-or-jwe-for-the-key-file-2026-11-13.md)) |
| an own format, or own scrypt stanza code to avoid the string copies | crypto code of our own, and scrypt would still keep a copy |
| a FIDO2 token | needs a stanza and a derivation of our own, and a token; another question |
| several keys in one file | a new key would rewrite the file |
| a plain encrypted PKCS#8 file | the Go standard library neither reads nor writes one |
| the function in package `software` | every user of the driver would link age |
