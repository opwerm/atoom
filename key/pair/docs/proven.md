# The proven key, on one page

The form `atoom-key-pair-proven-v1`: a small key, sealed for a pair as in [`atoom-key-pair-v1`](README.md), that also proves which pair sealed it. This page, that one and the standards that they name are enough to write a reader again.

Use it where the sealed key lies in a place that others can write, and the recipient must know who made it. Use the first form where the maker has no pair, or where nobody asks who it was.

## The keys

They are those of the first form, for both sides. The **maker** is a pair too, and the **recipient** may be the maker itself. No new key is made for this form.

## What is sealed

[HPKE](https://www.rfc-editor.org/rfc/rfc9180), base mode, for the recipient, with the KEM and the KDF of the first form. It seals nothing itself: it only exports a secret.

| Part | Value |
| --- | --- |
| KEM | MLKEM1024-P384, number 0x0051, of draft-ietf-hpke-pq-05 |
| KDF | HKDF-SHA384, number 0x0002 |
| AEAD | export-only, number 0xFFFF |
| `info` | the name of the form, one zero octet, then three fields, each after its length in four octets, big-endian: the maker's public pair (1,665 octets), the recipient's public pair (1,665 octets), the binding |
| `enc`, the encapsulated key | as in the first form: the ML-KEM ciphertext (1,568 octets), then a fresh P-384 point (97 octets) |

```text
first  = Export("maker", 48)                       RFC 9180, section 5.3
second = the X coordinate of the P-384 agreement of the maker's and the recipient's keys, 48 octets
key    = HKDF-SHA384(first | second, no salt, info = the name of the form | one zero octet | enc), 32 octets
sealed = AES-256-GCM(key, a nonce of 12 zero octets, no additional data)
```

No salt means 48 zero octets (RFC 5869). The nonce may be zero because `enc` is fresh, so each key seals one message.

The lengths are those of the first form. The binding is never empty and is shorter than 4 GiB. The host stores the name of the form beside the sealed key, to know how to read it and not whether to trust it.

## Reading

1. **Where the maker must be known, accept this form alone.** Your configuration decides that, never the stored name: whoever can write the store can put `atoom-key-pair-v1` there, beside a key that public keys alone have made. Refuse the lengths that the first form refuses.
2. **Take the maker from what you trust**, your own configuration for instance, and never from where the sealed key lies. A label beside the key may choose from your list, and a label that is not in it is refused.
3. Refuse a point of `enc` that is not on the curve. Until here no card is asked.
4. Open HPKE with your two halves and export (one agreement). Agree with the maker's P-384 key (a second one), and keep the zeros at the start of the answer: it is always 48 octets. Derive, open. When the tag does not fit, there is one answer: it does not open.

## What it proves, and what it does not

- **Only the maker or the recipient can have made it.** The recipient knows that it was not itself. It can prove nothing to a third party.
- **Whoever can use the recipient's P-384 key can name any maker to that recipient.** That half alone ends the proof. The secrecy of what was sealed ends only with both halves.
- **Using it once is enough.** The agreement of two pairs never changes, so whoever had one of the two cards make it once, or read it once, can name either of the two to the other until one of the two P-384 keys is replaced. A card does not help after that. So the right to ask for agreements with this key is the right to forge: give it to no other program. After a break-in, follow [the rule below](#what-the-host-must-do).
- **A stolen maker can name itself, and nobody else, to the others.** Between two other pairs its keys give nothing.
- **The proof rests on P-384 alone.** A quantum computer could forge a maker one day. It could not open what is sealed: that is as strong as in the first form. For a key that is read now this is enough. An archive that is first read after many years needs more.
- **A key that was genuine stays genuine.** When an old one is put back it opens.
- It says nothing about entries that hold no secret, a public key for instance. They need a keyed hash or a signature.

## What the host must do

**Choose the makers.** The list is the host's. A recovery key belongs in it only while something is being restored: it seals the keys for the new machines, each machine seals them again itself, and the recovery key leaves the list.

**Say in the binding which entry this is.** The binding holds the identity of the entry, or a key that a maker sealed for one entry opens at another. A host that must notice an old key that was put back also needs a number in the binding, and keeps the lowest one that it accepts outside the store. A number that only lies beside the key in the store proves nothing: whoever puts the old key back writes a new number beside it.

**Move from the first form in one step.** A key of the first form says nothing about its maker, so sealing it again takes it on trust, once. Do that in a step of its own, where the store is known to be good. Afterwards the host opens the first form no more.

**Before a maker leaves the list as planned, seal again what it made.** A recipient that no longer names a maker can open nothing of what that maker sealed for it. So each recipient first opens those keys and seals them again, for itself or by another maker of the list; and so does whoever holds a recovery key.

**When a maker may have been stolen, take it off the list first, and do not seal its keys again.** The store may hold keys that the thief made in its name, and sealing one again would give it a good maker. Take the keys from a copy that is older than the theft or from another source that you trust, or replace what they protect.

**A machine that was broken into is a stolen recipient too.** The thief can name any maker to it, also an honest one that stays on the list. So its old public pair leaves every list, and nothing that was sealed for it is moved to its new pair, whoever is named as the maker. Another machine that was not broken into seals the keys for the new pair, from entries of its own that the stolen one did not make.

**Try the maker's card before you rely on it.** When the card holds another key than the public half says, sealing gives no error and the recipient can open nothing. A maker that seals a key for itself at its start and opens it sees this. A host that replaces a sealed key keeps the old one until the recipient has opened the new one.

**Never keep the agreement of two pairs.** It is asked for each time, never stored and never logged.

## Test vectors

[vectors.json](../testdata/proven-v1/vectors.json) has three pairs, keys that open and keys that must be refused. The agreement of `a` and `c` begins with a zero octet, for a reader that would drop it. The keys are public and for tests only. The file is never edited.
