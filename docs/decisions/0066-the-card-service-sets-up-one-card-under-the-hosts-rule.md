# 0066. The card service sets up one card, under the host's rule and with the host's management key

Status: accepted, 2026-12-25; partly superseded by [0070](0070-the-card-service-proves-a-puk-and-is-a-go-interface.md): there is a `CheckPuk` (choice 2), a twelfth call, and the calls are also a Go interface. Builds the `CardService` that [0026](0026-one-yubikey-driver-over-direct-usb.md) and [0033](0033-the-card-driver-lives-in-atoom.md) decided, and settles what they left open about its fields and reasons. It differs from 0026 in two points, both under [Decision](#decision): the management key is always set with touch, and a key is made by a call of its own and not through `Ensure`.

## Context

A host that makes root keys needs the driver `key/yubikey` to set up the PIV part of a card: its PIN, its PUK, its management key and the key itself. Until now the driver only used keys, and made one only on a card with the factory management key.

These calls can ruin a card. A wrong PIN or PUK spends one of a few tries, a deleted key is gone, and a management key that nobody holds closes the card. A card can also be pulled out between a command and its answer, and then nobody knows whether the command was carried out.

The vendor's documentation says what the commands look like. It is silent on several points that a host cares about. The hand test of 2026-12-25 on one real card (firmware 5.8.0) passed and settled most of them ([the list](../../key/yubikey/docs/card-service.md#what-is-not-confirmed)).

## Decision

[The page of the card service](../../key/yubikey/docs/card-service.md) states each call, its refusals and the sources. In short:

1. **Eleven calls** in `atoom.key.card.v1alpha1.CardService`: `Describe`, `ChangePin`, `ChangePuk`, `UnblockPin`, `SetManagementKey`, `CheckManagementKey`, `MakeKey`, `DeleteKey`, `WriteCertificate`, `ReadCertificate`, `ReadUnacceptedAttestation`. Only `key/yubikey` serves them.
2. **Off unless the host turns it on, with a rule that decides each call.** There is no default rule, and a start without one fails.
3. **The host keeps the management key.** It is AES-192, made by the host, handed in for each call, and always set with touch. The driver never stores it, on the card or elsewhere, and has no call that sets one without touch.
4. **`MakeKey` is a call of its own.** It carries the management key, which `Ensure` of the key port cannot. `Ensure` refuses what it refused before. The attestation stays on the key port.
5. **One command that changes the card in each call, sent once.** Everything that can be checked is checked before it: the slot, the key in it, the tries left, the caller still being there.
6. **Every refusal says what became of the card,** as a typed detail: not sent, answered, or unknown, with the parts of the card concerned. Each part can be read back with `Describe`, `CheckManagementKey` or `ReadCertificate`.
7. **The last try needs two yeses:** a field of the request and the host's rule.
8. **One session for both services.** They share the card, the queue and the token. After each call that sent a secret the driver powers the card on anew, so that nothing stays authenticated.
9. **The certificate object is the host's octets.** The driver checks the size and adds the wrapping of the standard. A slot needs no key to hold one.
10. **What cannot be asked for:** a reset, a write to slot f9, a configuration lock, a management key on the card. The PIV layer of the driver has no function for them, and a test watches every command that is sent.
11. **The handler reads binary Protobuf only,** uncompressed and at most 16 KiB. A decoder of JSON repeats in its error what it could not read, which here is a secret.
12. **A held PIN never becomes a way to guess or to block.** The card checks every `Unlock`; a refused `ChangePin` wipes the held PIN; the counter is read before a held PIN is sent.
13. **A proof that cannot be read is not a bad proof.** The key is not served, is not named for deletion, and its attestation is read again at the next use.
14. **A refused proof can be read, never accepted.** `ReadUnacceptedAttestation` hands the host the certificates of a declared slot whose key is not served, and names the part that failed. It is a call of its own, so that the host's rule decides it apart from `Describe`, and the key port's `Attest` keeps meaning "accepted". No call lets the host tell the driver to serve the key: a newer issuer reaches the driver through its pinned list.

## Choices

The owner accepted the answers below on 2026-12-25, and the code follows them. Each can change later without touching the others.

| # | Question | Answer | The other way |
| --- | --- | --- | --- |
| 1 | May `UnblockPin` run while the PIN still has tries? | No, `pin_not_blocked`. The PUK is used only when it is needed | allow it, for a host whose PIN is lost and not blocked. Today that host must first use up the tries |
| 2 | A call that checks a PIN or a PUK, for a stop between two values that are both not factory ones? | No. `Unlock` already checks a PIN. For a PUK the host repeats the change, at the cost of a try | a `CheckPin` and a `CheckPuk` that say they cost a try when wrong |
| 3 | Two reasons in place of `management_key_or_touch`? | No. One reason and `waited_ms`: the hand test showed the same status word for both, and only the time differs (14.5 s without a touch, the moment of the touch with a wrong key) | split them now, on numbers from older cards |
| 4 | May the driver start on a card whose declared slot holds a key it refuses? | Only with `StartWithRefusedKeys`. The default refuses the start, as before | always start when the card service is on |
| 5 | The call that closes a card for good (rule 8 of 0033)? | Later, in a change of its own. The consumer of today keeps its management key | build it now: the driver sets a random key and forgets it |
| 6 | Which characters may a new PIN or PUK have? | Printable ASCII, 6 to 8. The vendor asks for ASCII in a PUK from firmware 5.7, and a person can type these | any octets, or digits only |
| 7 | From which firmware does `DeleteKey` work? | From the driver's floor, 5.7.0, as the vendor's library says. A card that does not know the command is refused with `firmware` | from 5.7.4, as the vendor's technical manual says |
| 8 | Who runs the hand test, and on which card? | The owner, on a card that holds nothing, before a release that calls this service ready. Done on 2026-12-25, passed | release it as written, with the list of what is not confirmed |

## Consequences

- A host can prepare a card with atoom alone. Its procedure, the prompts and the record of the event stay its own.
- A host that loses its management key can still sign with the card, and can never again make or delete a key on it without a reset by another tool.
- A person touches the card once for each call that needs the management key.
- The simulated card of `key/pivattest/pivtest` learns four commands. What it guesses is marked there (R47 to R49) and listed on the page.
- PIN, PUK and management key pass through buffers of Connect and Protobuf that the driver cannot wipe. The host hardens its process ([0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)) and prefers to call the service in process.
- Not built: closing a card, RSA, the PIN release, a thin main. Nor reading which applications of the card are enabled or whether a configuration lock is set: that is the card's management application, which this driver never selects, so a host reads it itself, and releases the interface before it starts the driver.

## Roads not taken

| Road | Why not |
| --- | --- |
| The management key kept on the card under the PIN, as other tools offer | whoever has the PIN could then replace the keys |
| The driver makes the management key and returns it | the value would travel once more, and the host seals it anyway |
| Repeating a command after a lost answer | a repeated PIN or PUK can spend the last try, and a repeated generation would replace the key that was just made |
| Undoing a change that failed halfway | each call has one change, so there is no half |
| The driver reads the card back itself after an unknown outcome | the card is often gone, a check of the management key needs a touch, and the host has the order of its steps |
| An error text that says what may have changed | a host would have to read prose to decide |
| A session that the host opens and closes around several calls | a host that stops in the middle would leave a card with the management key authenticated |
| The driver checks that the certificate is an X.509 one | the consumer writes a placeholder, and the card does not check either |
