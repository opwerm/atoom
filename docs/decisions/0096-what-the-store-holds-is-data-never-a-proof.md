# 0096. What the store holds is data, never a proof

Status: accepted, 2027-01-01 (the owner's decision). Built, released in 0.38.0; this text was published later ([what a user reads](../security-0.38-0.42.md)). What 0.40.1 and 0.42.0 added is [below](#what-came-after). It amends [0040](0040-one-wrap-method-for-the-seal-block.md) (the form of a wrap), and [0024](0024-the-rotation-ring-of-the-token-block.md) and [0050](0050-working-keys-are-wrapped-and-the-token-blocks-ring-mints-its-own-generations.md) (what a ring believes). It keeps [0079](0079-the-key-and-seal-contracts-do-not-break.md), with one rule of it replaced (below).

## Context

The seal block keeps its data keys, wrapped, in the store. The token block keeps the public keys of its ring there. Both took what the store held for what they had written. A wrap needs only the recipient's public key to be made, and an entry of a ring needs nothing, so whoever could write the store could give either block a key of its own. No private key and no older value was open to such a writer; what was sealed or accepted afterwards was not safe. Often more people and programs can write a store than can use its keys.

## Decision

1. **A wrap says who made it, and proves it.** The key that wraps a data key comes from two agreements (the one-pass unified model of NIST SP 800-56A, C(1e, 2s)): an ephemeral key with the recipient, and the maker's own wrapping key with the recipient. No new key is needed. The maker's public key comes from the host: from its configuration, or from a list that the host must verify when it is kept in the store.
2. **An entry of a ring carries a keyed hash** under a data key of the seal block that is the ring's own. A wrapped pair that a minter leaves is proven by its blob: only who may encrypt under the root can make one, and the seal block says whether it opens to the pair of its kid (`CheckWrapped`).
3. **What proves nothing is not used, and is told to the host** (`wrap.untrusted`, `ring.untrusted_key`). A ring forgets such entries when they fill its item. A key port or a seal block that does not answer is a failure, never a wrong proof.
4. **The host says which step of the move it is at**, and there is no default: `seal.Options.Wraps` and `token.Options.Entries`. The seal block moves first, and the token block refuses the other order. Keyed hashes get new keys with the move.
5. **A writer can still do harm**, and the page of each block describes it: remove or damage items, put back what was genuine once, stop the service. For a key that must not come back, the host has settings outside the store: `Purpose.MinGeneration` and `Options.Revoked`.

## What came after

A proven wrap stops a writer of the store from choosing a key. It does not stop the writer from deciding which of the genuine keys an instance sees. Two later releases are about that.

- **0.40.1:** a running instance remembers the generations that it has used. While it runs, it does not go back to an older one without a word, and its rotations give no number that it has used a second key. An instance that is started again knows only what the store holds. No key is made at a number while that number has a compromised mark.
- **0.42.0:** [record 0100](0100-which-generation-of-a-data-key-is-current.md) says which generation is the current one: the highest that is near enough to the ones below it. Where there is no usable key and no least generation, the lowest that is there counts. A least generation makes no key by itself, so item 5 reads with 0100: below that floor, seals are refused until a rotation.

## Consequences

- An open of a data key is two calls of `Ecdh` in place of one, and a key that is made is one for each recipient. Both are per key and life of the cache, not per value.
- A key driver must take the public half of its own key as the peer of an agreement. The conformance kit of the key port has a case for it.
- An instance that leaves the list of recipients is named in `Options.FormerMakers` until the others have written its wraps again.
- Values sealed before the move open only until a date that the host names (`Options.OpenFirstFormUntil`), and a host with short-lived values names none.

## How it keeps record 0079

This is a fault of security that is closed, section 4 of [0079](0079-the-key-and-seal-contracts-do-not-break.md), and not a break of a contract:

- **The wire** only gets new fields and one new call.
- **The first form is still read.** Every release opens a wrap of the first form, with no end date in atoom. Whether an installation still accepts one is its host's choice (`Options.OpenFirstFormUntil`), because nobody can tell a genuine one from a planted one.
- **A keyed hash** is the same octets for the same key, label and input, as before. The move gives a line new keys, so its hashes change at the host's switch, and not by the update to 0.38.0 itself.
- **The rule "a new stored form is written one release after the first that reads it" is replaced here by the two settings.** The release that knows the new form writes it only when the host says so, and the host says so when every instance runs that release. It has the same effect without a second release.
- **Fixed bytes:** a vector for the proven wrap and one for the keyed hash, which 0079 still asked for. They are never edited.

## Roads not taken

| Road | Why not |
| --- | --- |
| A signature over each wrap and entry | A signing key more for every instance, and who may sign must then be managed too. An agreement with the wrapping key that is there does the same |
| A symmetric key in the configuration | It can be copied. The keys of the blocks never leave their store |
| Refuse to start over an item that proves nothing | A writer could stop every start with one item |
| Take over the wraps of the first form at the move | Nobody can tell a genuine one from another |
| Only limit who writes the store | Needed as well, but it is the host's work, and a fault there would open the blocks again |
| A hash over marks and counters | Taking one out stays possible, and that is the harmful direction |
