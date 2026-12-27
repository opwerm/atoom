# The key pair, on one page

The form `atoom-key-pair-v1`: a small key, sealed for an ML-KEM-1024 key and a P-384 key together. This page and the standards that it names are enough to write a reader again; a test of the Go module does so, and the Rust crate is written so, with no HPKE library.

## The keys

| Half | Private | Public |
| --- | --- | --- |
| ML-KEM-1024 (FIPS 203) | the seed, 64 octets: `d`, then `z` | the encapsulation key, 1,568 octets |
| ECDH on P-384 | a card, another process, or 48 octets, big-endian, with leading zeros | the uncompressed point, 97 octets |

The public pair is both public halves in one piece, ML-KEM first: 1,665 octets. Its **label** is the SHA-256 of these octets as lower-case base32 without padding, 52 characters.

Make each half from random octets of its own. The draft can derive both from one seed of 32 octets; this form does not use it, because a half on a card has no such seed, and the derivation is a part of the draft that may change. The two keys are keys of finished standards and stay the same when the draft changes.

## What is sealed

[HPKE](https://www.rfc-editor.org/rfc/rfc9180), base mode, one message, no additional data:

| Part | Value |
| --- | --- |
| KEM | MLKEM1024-P384, number 0x0051, of draft-ietf-hpke-pq-05 |
| KDF | HKDF-SHA384, number 0x0002 |
| AEAD | AES-256-GCM, number 0x0002 |
| `info` | the name of the form, one zero octet, the binding |
| `enc`, the encapsulated key | the ML-KEM ciphertext (1,568 octets), then a fresh P-384 point (97 octets) |
| the sealed key | the key, 1 to 4,096 octets, and a tag of 16 octets |

So a key of 32 octets takes 1,713 octets.

**The binding** is the caller's: what the key is for. It is not empty, not secret and not stored here.

**The name of the form** stands in `info`, so a key that was sealed under one name never opens under another. The host also stores the name beside the sealed key, because nothing in the octets says it.

## How the two secrets become one

The KEM of the draft gives one shared secret of 32 octets:

```text
first  = ML-KEM-1024 decapsulation of the ciphertext
second = the X coordinate of the P-384 agreement, 48 octets
shared = SHA3-256( first | second | the fresh point | the recipient's point | "MLKEM1024-P384" )
```

HPKE then derives the key and the nonce from `shared` and `info` (RFC 9180, section 5.1, with the numbers above).

## Reading

1. Refuse an unknown name of the form, an encapsulated key that is not 1,665 octets long, and a sealed key without room for a key and its tag.
2. Refuse a point that is not on the curve. Until here no card is asked.
3. Decapsulate, agree once, derive, open. When the tag does not fit, there is one answer: it does not open. ML-KEM gives a secret for a damaged ciphertext too, so nobody can tell which half was wrong.

## When the draft changes

`atoom-key-pair-v1` stands for draft 05. Another draft gets another name, with the same keys, and this one stays readable. **So do not keep a file for years with a key of this form alone:** [record 0081](../../../docs/decisions/0081-sealed-files.md) asks for a recovery key of age's own kind beside it until the draft is final.

## Test vectors

[vectors.json](../testdata/v1/vectors.json) has the keys, the label, two sealed keys that open and five that must be refused. The keys are public and for tests only. The P-384 private key begins with a zero octet, because a reader that drops it fails with one key in 256. The file is never edited.

## Tried

On 2026-12-27, on x86-64:

| What | Result |
| --- | --- |
| Go 1.27.5, `crypto/hpke` | makes and opens |
| a reader in Go from this page alone | opens both vectors, refuses the five |
| Rust 1.100.1, the crate of this directory over `aws-lc-rs` 1.20.0 | makes and opens; the same vectors |
| the same crate for arm64 (emulated) and for musl | the same |

The second vector was made by a Rust program that was written before the crate, with another library for the seed.

**On a small arm64 board with a real card** the pair opened the keys of sealed files, with its P-384 half in the card and with both halves in software ([the numbers](../../../programs/unseal/README.md#on-a-small-board-with-a-real-card)). Most of the time is the agreement in the card, which was [measured alone](../../yubikey/docs/research/yubikey-speed-and-pin-release-2026-12-27.md).
