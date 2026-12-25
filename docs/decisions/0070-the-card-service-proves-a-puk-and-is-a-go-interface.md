# 0070. The card service proves a PUK, and is also a Go interface

Status: accepted, 2026-12-25 (asked for by a consumer that sets up cards). Adds to [0066](0066-the-card-service-sets-up-one-card-under-the-hosts-rule.md) and supersedes its choice 2 for the PUK, and its count of eleven calls.

## Context

A host that stops half way through preparing a card does not know whether the old or the new PUK is on it. [0066](0066-the-card-service-sets-up-one-card-under-the-hosts-rule.md) told it to repeat the change, but the driver refuses a change whose new value is the current one, and a repeated change cannot tell the two apart without setting something.

The card service takes PIN, PUK and management key in Protobuf messages. The buffers that read them are not wiped, also when the host is a Go program in the driver's own process that keeps these values in locked memory.

## Decision

1. **A twelfth call, `CheckPuk`.** It is CHANGE REFERENCE DATA of the PUK with the value as the old and as the new one, since the card has no command that only checks. A right PUK gives all tries back (measured on firmware 5.8.0 with the factory PUK), a wrong one spends one. The guard of the last try is that of `ChangePuk`. `ChangePuk` still refuses a new value that is the current one.
2. **The calls in Go, `Service.CardSetup`.** One implementation serves it and the RPC handler; the handler decodes and encodes. No rule is on one path only.
3. **Secrets are byte slices of the caller.** The driver never writes them or keeps them, copies them into locked memory, and wipes each copy it can. What it cannot wipe is listed on [the page](../../key/yubikey/docs/card-service.md#secrets).
4. **Typed errors** that say the kind of refusal, whether the one command that can change the card was sent, whether a try may have been spent and whether the card may have changed. A failure between the hand-over of that command to the reader and its whole status word is "unknown".

5. **Unlock in Go is an interface of its own, `Service.Unlocker`,** and not part of `CardSetup`. Unlock belongs to the key port and works with the card service off, while `CardSetup` exists only with it; and a host gives the two to different places. It has the same errors, and the same rule about where it is reachable as `UnlockHandler`.
6. **A test package, `key/yubikey/yubikeytest`,** gives the real driver over a simulated card to other modules. The driver gets the simulated bus through an internal package, so that no program can. It also gives the certificates of its simulated maker, with no private key, and a start that returns its error.
7. **A few more sentinels:** `ErrNoCard`, `ErrFirmwareFloor` and `ErrCardAbsent`. The reasons and the texts do not change.
8. **The rule sees `Replace` and `Remove`** of a `WriteCertificate`, so that a host can allow a first write and forbid what destroys one.
9. **`MakeKey` answers with the attestation** that the driver read and checked, and its signer, in two added fields. No command is added.

## Consequences

- The contract grows by one call. A host's rule sees the verb `CheckPuk`: a rule that allows verbs by name does not allow it until it says so.
- The refusals of a remote caller already state the same facts (the reason, and `CardOutcome`); they do not change.
- A card whose own rules refuse the PUK as a new value cannot be checked this way. The call says `value` and proves nothing.
- A card of firmware 5.8.0 takes its factory PUK as its own new value, keeps its "factory" flag and gives the tries back (measured). Other firmware, and a PUK that is not the factory one, are not measured.

## Roads not taken

| Road | Why not |
| --- | --- |
| `ChangePuk` takes a new value that is the current one | a caller's mistake would pass as a change, and the call would mean two things |
| `CheckPin` as well | `Unlock` already checks a PIN |
| `CheckPuk` answers right or wrong as a result, as `CheckManagementKey` does | a wrong PUK costs a try; it is refused as every other wrong PUK is, with the tries left |
| `UnblockPin` as the check of a PUK | it needs a blocked PIN and sets a new one |
| A Go interface beside the handler with its own steps | a rule would exist twice |
| `Unlock` as methods of `CardSetup` | a host with the card service off would have no Unlock in Go |
| An option of `yubikey.Options` for the bus | a program could use it by mistake |
| A new reason for no card or an old firmware | a remote caller would see another word for the same refusal |
| A verb of its own for a replace or a remove | a rule that allows `WriteCertificate` by name would no longer decide all of it |
