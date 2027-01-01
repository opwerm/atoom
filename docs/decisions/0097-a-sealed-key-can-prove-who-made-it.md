# 0097. A sealed key can prove which pair made it

Status: accepted, 2026-12-29 (the owner's decision). It adds a form to [`key/pair`](../../key/pair/README.md) beside the one of [0081](0081-sealed-files.md), section 2, which stays as it is.

## Context

`key/pair` seals a small key for a pair of keys, and public keys are enough to do it. That is right for a file that anybody may send. A program that keeps its own data keys sealed in a store asks for more: it wants to know that one of its own machines made the key it opens.

## Decision

1. **A second form, `atoom-key-pair-proven-v1`** ([on one page](../../key/pair/docs/proven.md)). It mixes the agreement of the maker's and the recipient's P-384 keys into the key that seals. The keys and the lengths are those of the first form.
2. **The recipient names the maker,** one for each call, from its own configuration. The library keeps no list and reads no label.
3. **Neither form opens as the other,** and each has calls of its own (`SealTo` and `OpenFrom`), so a host that needs the maker calls `OpenFrom` alone. The name of the form in the store must not choose the call: whoever writes the store would choose too.
4. **The first form stays,** for sealed files and for whoever has no pair, and is readable for as long as atoom exists.

## Consequences

- Sealing needs the maker's card: one agreement, where the first form asks for none. Opening asks for two in place of one.
- The proof is for the recipient alone, and rests on P-384. Secrecy still rests on both halves.
- **Whoever uses the P-384 key of the maker or of the recipient once, for the agreement of the two, can forge in the name of either to the other** until one of the keys is replaced, because their agreement never changes. A signature would not have this fault. It is accepted because such a user is already inside one of the two machines, and because the key is given to no other program.
- An old key that was genuine still opens. A host that must notice it puts a number in the binding and keeps the lowest one it accepts outside the store.
- A machine that was stolen leaves every list at once, and neither what it sealed nor what was sealed for it is sealed again on trust. Only a planned departure is that simple.

## Roads not taken

| Road | Why not |
| --- | --- |
| A signature of the maker (ES384) | A second key on each machine and a list of its own. It would prove the maker to others too, which nobody asks for. Its gain: use of the recipient's key would forge nothing, and use of the maker's would forge one key and no more. To be weighed again once the first hosts run with this form; it would come beside it, as a form of its own |
| A signature that holds against a quantum computer | No card we use makes one, so its key would lie in software. It can come later, as a form of its own, for archives |
| The authenticated modes of HPKE | The one with the sender's key does not exist for this KEM, and Go's library offers neither |
| Change the first form | Files are sealed with it |
