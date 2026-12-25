# The card service

`CardService` of `atoom.key.card.v1alpha1` sets up the PIV application of the card that the driver holds: its PIN, its PUK, its management key, its keys and their certificate objects ([record 0066](../../../docs/decisions/0066-the-card-service-sets-up-one-card-under-the-hosts-rule.md), [record 0070](../../../docs/decisions/0070-the-card-service-proves-a-puk-and-is-a-go-interface.md)). The contract is [card.proto](../../proto/atoom/key/card/v1alpha1/card.proto). A Go host in the driver's process has [the same calls in Go](#the-calls-in-go).

It is tested against a simulated card, and its [hand test](#the-hand-test) passed on a real one, a YubiKey 5 with firmware 5.8.0, on 2026-12-25. [What no source confirms](#what-is-not-confirmed) lists what that run showed and what is still open.

## Turning it on

```go
s, err := yubikey.New(yubikey.Options{
	Serial:   serial,
	Purposes: purposes, // each with its slot, PIN policy and touch policy
	Card: &yubikey.CardOptions{
		Allow: func(ctx context.Context, call yubikey.CardCall) error { return rule(ctx, call) },
	},
})
path, handler, err := s.CardHandler()
// or, in the same process: setup, err := s.CardSetup()
```

- **Off by default.** Without `Options.Card`, `CardHandler` and `CardSetup` are `ErrCardOff`. A start with `Options.Card` and no `Allow` is `ErrCardRule`.
- **The host's rule decides every call.** `Allow` is asked first, before the fields of the request are looked at and before the card. A request that is refused before it is read, [below](#what-the-handler-reads), never reaches the rule. It is given the verb, the slot and the purpose as they were sent, whether the caller asks to use the last try, and for `WriteCertificate` the fields `Replace` and `Remove`: a rule may let a certificate be written into an empty slot (both false) and refuse the rest. `Replace` is what the caller asks, also when the slot turns out to be empty. An error refuses the call (`caller`); its text is not logged.
- **The handler is apart** from `Handler` and `UnlockHandler`. A host mounts it where only the people who set up cards reach it. The requests carry a PIN, a PUK and a management key.
- **`StartWithRefusedKeys`** starts the driver although a declared slot holds a key that it does not adopt. That purpose is then absent on the key port. It is for the host that wants to look at such a card, [judge the key](#a-key-that-the-driver-does-not-accept) or delete it. By default the start fails.

The start needs what the key port needs: the card with the given serial, firmware 5.7 or later, and the attestation certificate of the maker in slot f9. When no card with the serial is found, the error of `New` is `ErrNoCard`; a firmware below the floor is `ErrFirmwareFloor` (and still a `*Problems`).

## Proving a PUK

A host that stopped half way through a change of the PUK does not know whether the old or the new one is on the card. It calls **`CheckPuk`** with the new one and then, when the card refused that, with the old one, once each. **With one try left, do not spend it on a guess:** either value may be the wrong one, and the PUK is then blocked for good.

**Measured on firmware 5.8.0** with the factory PUK: the card takes it as its own new value and still says "factory: yes"; a wrong value then leaves 2 of 3 tries, and the right one brings back 3. **Open:** other firmware, and a PUK that is not the factory one.

The card has no command that only checks a PUK. `CheckPuk` is **CHANGE REFERENCE DATA of the PUK with the value as the old and as the new one**: a right PUK is "changed" to itself, and the card puts the PUK's counter back to its maximum. It takes any value that can be a PUK on a card, 6 to 8 octets that do not end in `FF`: the rules for a new value (printable, not the factory one) do not apply, since nothing new is set. It does not touch the PIN's counter, and a PIN that the driver holds stays.

| The card and the call | Sent | Tries of the PUK | Answer |
| --- | --- | --- | --- |
| right PUK, two tries or more | yes | all again, also those that were used | success |
| wrong PUK, two tries or more | yes | one spent | `puk`, `ANSWERED`, `PUK_TRIES`, `tries_left` |
| one try left, or the card does not say how many; `allow_last_try` not set | no | none | `puk_retries`, `NOT_SENT` |
| the same with `allow_last_try`, and the rule allows it: right | yes | all again | success |
| the same: wrong | yes | the last one: blocked | `puk_blocked`, `ANSWERED`, `tries_left` 0 |
| blocked | no | none | `puk_blocked`, `NOT_SENT` |
| not 6 to 8 octets, or ending in `FF` | no | none | `puk` (`invalid_argument`), `NOT_SENT` |
| the factory PUK, on a card that takes it as a new value (firmware 5.8.0 does) | yes | as for any right or wrong value | success when it is the card's |
| a value that the card's own rules refuse as a new value (`6985`, `6A80`): a factory PUK or a simple one under a PIN-complexity setting, a value of another tool that is not printable | yes | what the counter says, which the driver reads again: `tries_left`, and `PUK_TRIES` only when it moved | `value`, `ANSWERED` |
| the card is lost or the answer is | maybe | none, one spent, or all again: nobody knows | `card` or `store`, `UNKNOWN`, `PUK_TRIES` |

- **A refusal with `value` proves nothing.** Nothing says whether the card looked at the old value before it refused the new one. The host does not count the value as wrong or right. It has no way to check such a PUK here; `UnblockPin`, on a blocked PIN, is the call that sends a PUK with no new value of the PUK.
- **The value never changes,** so `UNKNOWN` names only the counter. Calling again is safe for the value and may cost one try.
- **`Describe` says "factory" as before:** a card of firmware 5.8.0 answers from the value. The simulated card differs: it answers from whether the value was ever changed, so after `CheckPuk` of the factory PUK it says "no".

## The calls in Go

`Service.CardSetup()` gives a `CardSetup`: the calls of the service as Go methods, with no Protobuf message between. **One implementation serves it and the handler**: the host's rule, the guard of the tries, the proof of the right card, the refusals, the journal lines and the order of the steps are the same, and the handler only decodes and encodes. A table of the refusals runs on both paths (`TestEveryRefusalHoldsOnBothPaths`).

```go
setup, err := s.CardSetup()
err = setup.ChangePuk(ctx, current, next, false) // current, next: []byte of the caller's
```

| Method | As the call |
| --- | --- |
| `Describe(ctx)` | `Describe`, in Go types; a number that the card does not report is -1 |
| `ChangePin`, `ChangePuk(ctx, current, next, allowLastTry)` | the same |
| `CheckPuk(ctx, puk, allowLastTry)` | the same |
| `UnblockPin(ctx, puk, next, allowLastTry)` | the same |
| `SetManagementKey(ctx, current, next)` | the same |
| `CheckManagementKey(ctx, key)` | the same; a wrong key is a result, not an error |
| `MakeKey(ctx, purpose, managementKey)` | the same; `CardNewKey` has the attestation and its signer |
| `DeleteKey(ctx, slot, expectedSPKI, managementKey)` | the same |
| `WriteCertificate(ctx, CardCertificateWrite, managementKey)` | the same |
| `ReadCertificate`, `ReadUnacceptedAttestation(ctx, slot)` | the same |

**Whose memory.** PIN, PUK and management key are `[]byte`, never `string`. **The caller owns them and wipes them.** The driver does not write them, keeps no reference after the call returns, and does not copy them into memory that is not locked, except as [below](#secrets). Every copy that it can wipe, it wipes before the call returns, also on an error and on a panic. A caller does not change a slice while its call runs. (The handler does clear the slices of a request: those are the driver's.)

**Errors.** Every error of a method is a `*CardError`. It holds no secret. `errors.As` gives it; `errors.Is` tells the kinds apart with no text read:

| `errors.Is` | When |
| --- | --- |
| `ErrCardWrongSecret` | the card compared the PIN, the PUK or the management key and refused it; `TriesLeft()` for a PIN or a PUK |
| `ErrCardBlocked` | no try left: found before anything was sent; or the card answered `6983` to the value, which it then did not compare; or the refusal of the last try (then also a wrong secret) |
| `ErrCardTooFewTries` | one try left, or the card does not say, and the last one was not allowed; nothing sent |
| `ErrCardNoTouch` | a card that wants a touch refused the management key: nobody touched in time, or the key is wrong; `Waited()` |
| `ErrCardValue` | a new value that the driver or the card does not take (reason `value`) |
| `ErrCardGone` | reason `card` or `interface_busy` |
| `ErrNoCard` | with `ErrCardGone`: the card was looked for again and no card with the serial was found |
| `ErrFirmwareFloor` | with `ErrCardGone`: the card that was found again has a firmware below the floor |
| `ErrCardAbsent` | reason `absent`: no certificate or key in the slot that the call names |
| `ErrCardOutcomeUnknown` | the command was sent and no usable answer came |
| `context.Canceled` | the caller cancelled its context before the command was sent |
| `context.DeadlineExceeded` | the caller's deadline ran out before the command was sent; the reason is `canceled`, as for a cancel |

`Reason()`, `Field()`, `Change()` and `Parts()` give the rest: the same words and values as the detail a remote caller gets.

**What "sent" means.** One call has at most one command that can change the card or spend a try: CHANGE REFERENCE DATA, RESET RETRY COUNTER, SET MANAGEMENT KEY, GENERATE, DELETE KEY or PUT DATA. Reading the card (the counters, the metadata, the objects, the attestations) and authenticating the management key, which has no counter, are not it.

- **`Sent()` is false:** the driver did not give the command to its reader. Of a command in parts (a long certificate), the last part was not given: the card runs nothing before it. The card has the values and the counters that it had.
- **`Sent()` is true:** the command was given to the reader. With `Change()` `CardAnswered` the card said what it did. With `CardUnknown` nobody knows: the card may never have got it. The driver errs to this side, for every failure from the hand-over until the whole status word is in: a lost card, a USB error, a time limit.
- **`MayHaveSpentTry()`** says whether a try of the PIN or the PUK was spent or may have been; **`MayHaveChanged()`** whether something the card holds, not counting the counters, changed or may have.
- **A context that ends** stops a call only before the command. Once it is sent the driver waits for the answer.

**After `ErrCardOutcomeUnknown`** of a change, read the card back: for a new PUK `CheckPuk` with the new value and then with the old one; for a new PIN `Unlock` in the same order; for a management key `CheckManagementKey`; else `Describe` or `ReadCertificate`. With one try left of a PIN or a PUK, do not spend it on a guess: either value may be the wrong one, and a PUK is then blocked for good. `TestTheGoErrorOfACutAtEveryTransfer` cuts every changing call at every USB transfer.

## Unlock in Go

`Service.Unlocker()` gives an `Unlocker`: `Status`, `Unlock` and `Lock` of the unlock service as Go methods, over the same implementation. It needs no option. **A host hands it only to where an administrator, or the person at the card, reaches it,** and never to the callers of the key-store service: the same rule as for `UnlockHandler`.

```go
u := s.Unlocker()
err := u.Unlock(ctx, pin, yubikey.PINHoldOperation) // pin: []byte of the caller's
st, err := u.Status(ctx)                            // st.Locked; st.TriesLeft only when st.TriesKnown
err = u.Lock(ctx)
```

- **The PIN is the caller's.** The driver reads the slice, does not write it and does not keep it; the caller wipes it, and **does not change it while the call runs**. After success the driver holds **a copy of its own in locked memory**, as the hold says (`PINHoldOperation`, the zero value, or `PINHoldSession`), until it wipes it.
- **Errors** are `*CardError`, as for the card calls. The command that may spend a try is the `VERIFY` with the PIN. A wrong PIN is `ErrCardWrongSecret` with `TriesLeft()`; a lost answer to `VERIFY`, or a status word that does not say whether the card carried it out (`6F00`, `6581`), is `ErrCardOutcomeUnknown` with the part PIN tries; the PIN is wiped and not sent again.
- **`Lock` that fails before it got the card** (busy, a context that ended) leaves the PIN held.
- **`Status` on a card that cannot be reached** is no error: `TriesKnown` is false. It is also false while the PIN is verified, which hides the counter.
- A remote caller of the unlock service gets what it got before: the reason and the field, and no `CardOutcome`.

## What the handler reads

- **Binary Protobuf only:** Connect, gRPC and gRPC-Web with `proto`. A request in JSON is refused (`invalid_argument`) with a fixed text, and its body is not decoded: a decoder of JSON repeats in its error what it could not read, which here is a secret.
- **16 KiB at most** for one request (`resource_exhausted` above it). A host may set a lower limit with `connect.WithReadMaxBytes`; a higher one has no effect.
- **No compression.** A compressed request is refused (`unimplemented`), so that the limit on the body is the limit on the message.

A request refused here was not read: the rule was not asked and nothing was sent to the card, and the refusal is a plain Connect error with no detail.

## The calls

| Call | The card before | The card after | Read it back with |
| --- | --- | --- | --- |
| `Describe` | any | the same; no try is spent | |
| `ChangePin` | the current PIN, a try left | the new PIN, all tries | `Describe`: `pin.factory`, `pin.tries_left` |
| `ChangePuk` | the current PUK, a try left | the new PUK, all tries | `Describe`: `puk.factory`, `puk.tries_left` |
| `CheckPuk` | the PUK, a try left | the same PUK, all tries | `Describe`: `puk.tries_left` |
| `UnblockPin` | the PIN blocked; the PUK, a try left | the new PIN, all tries; the PUK has all its tries again | `Describe`: `pin.tries_left` |
| `SetManagementKey` | an AES-192 management key that the host knows | the host's AES-192 key, touch needed for each use | `Describe`: `management_key`; `CheckManagementKey` |
| `CheckManagementKey` | any AES-192 management key | the same | |
| `MakeKey` | the declared slot is empty | the slot holds a new key with the declared policies | `Describe`: the slot; `KeyStoreService.Attest` |
| `DeleteKey` | the slot holds the expected key | the slot is empty; its certificate object stays | `Describe`: the slot |
| `WriteCertificate` | no object, or `replace`; with `remove`, an object | the object holds the given octets, or is gone | `ReadCertificate` |
| `ReadCertificate` | any | the same | |
| `ReadUnacceptedAttestation` | the slot of a declared purpose holds a key that the driver does not serve | the same | |

**`Describe`** gives the serial, the firmware, the state of the PIN, the PUK and the management key, and the 24 key slots 9a, 9c, 9d, 9e and 82 to 95. For a slot with a key it gives the algorithm, the PIN policy, the touch policy, the origin (made on the card or imported), the public key of a P-256 or P-384 key, the declared purpose, and whether the driver serves it. What the card does not tell is `ANSWER_NOT_REPORTED`, an absent number or the word `not_reported`, and never a guess.

**A new PIN or PUK** is 6 to 8 printable ASCII characters, and neither the current nor the factory value. The factory values are PIN `123456` and PUK `12345678`.

**The last try.** The driver reads the counter first. With one try left, or when the card does not say how many are left, the call is refused (`pin_retries`, `puk_retries`), unless the request sets `allow_last_try` and the rule, which is told so, allows it. Each value is sent once.

**`CheckPuk`** proves a PUK and leaves it as it is ([below](#proving-a-puk)).

**A refused `ChangePin`,** once the command was sent, wipes the PIN that the driver holds and ends the card's verification: the driver is locked until the next `Unlock`. Were the PIN kept, the next use of a key would send it and reset the card's counter, and a caller could guess the PIN without end. `ChangePuk` and `UnblockPin` send the PUK, which the driver never holds, so nothing of the driver resets its counter.

**Tries left.** The status word `63Cx` counts to 15. When it says 15, the card may have more: the number is read from the metadata, and `tries_left` is left out when the card does not give it there.

**`UnblockPin`** is refused (`pin_not_blocked`) while the PIN has a try left: with the PIN known, `ChangePin` does it, and the PUK is not used without need.

**`SetManagementKey`** takes and sets only AES-192 keys, always with touch. The host makes the value from 24 random octets and keeps it. The driver refuses the factory key, the current key and a key of one repeated octet; it cannot tell whether a value is random. A card whose management key is of another type is refused (`management_key_type`).

**`CheckManagementKey`** tells which of two keys is on the card after a stop. The card has no counter of tries for this key. When the key of the card needs a touch, a refusal is `WRONG_OR_NOT_TOUCHED`, because the card gives one status word for both ([below](#touch-and-a-caller-that-goes)).

**`MakeKey`** answers with the public key and with the attestation of the new key: `attestation` and `attestation_signer`, both DER, the two certificates that the driver itself read and checked before it adopted the key. The card is not asked a second time. A refused `MakeKey` answers with neither; see [below](#a-key-that-the-driver-does-not-accept).

**`MakeKey`** makes the key that the host declared for the purpose: the slot, the algorithm and both policies come from the declaration and not from the request. A root key is a purpose declared `ES384` with PIN `always` and touch `always`. A slot is empty only when the card says so; any key in it is `occupied`. The driver then checks the attestation as at every start and serves the key on the key port. When the proof was read and is wrong, the refusal is `attestation`: the key is not served, and the host can delete it. When the card did not give the proof (a card that failed, was mute or garbled the exchange), the refusal is `attestation_unread`: the key is made and nothing says that it is bad. The driver reads the proof again at the next use of the key in the same session, and serves the key when it is right. A key without a checked proof is never served. The answers that count as the card's verdict are `6A80`, `6A82`, `6A88`, `6D00` and an answer of another shape than expected. `Ensure` is unchanged: it makes a key only with `AllowFactoryDefaults` and the factory management key.

**The attestation of a key that is already there** is `KeyStoreService.Attest`. It works for a key made in an earlier session or by an earlier process, since the driver adopts its declared keys again in every session. The answer has both certificates that the host needs for the chain to the maker's root: `attestation`, the certificate of the slot's key, and `attestation_signer`, the card's own attestation certificate, read from slot f9.

**`DeleteKey`** takes the slot and the public key that the caller expects there, as SubjectPublicKeyInfo. Another key is refused (`expected_key`), and so is a key whose public part the driver cannot read from the card, such as an RSA key. The command needs firmware 5.7. The driver refuses an older card at the start (`card.firmware: below the floor of 5.7.0`), and a card that does not know the command is refused with the reason `firmware`.

### A key that the driver does not accept

A host may know more than the driver: the maker may have a new intermediate certificate that the driver's [pinned list](../../pivattest/README.md) lacks and the host's list has. After `MakeKey` was refused (`attestation`, `attestation_unread`), or after a start with `StartWithRefusedKeys`, **`ReadUnacceptedAttestation`** takes the slot of a declared purpose and gives:

- `unaccepted_attestation`: the certificate that the card makes for the key of the slot, as the card gave it; empty when it gave none;
- `unaccepted_attestation_signer`: the card's own attestation certificate (slot f9), which signs it;
- `failure`: the part of the driver's check that failed. The check stops at the first one.

| `failure` | What it means |
| --- | --- |
| `CHAIN` | the certificates do not chain to the pinned certificates: an unknown issuer, a signature or a validity period that does not hold. **What the certificate states was not looked at**, so the host checks it all itself |
| `STATEMENT` | the key does not match the declaration: imported, another algorithm or policy, or the attestation states another slot, serial or key, a firmware below the floor, or lacks one of these |
| `UNREADABLE` | the card did not give what is checked, or the certificate does not parse: nothing is said about the key |
| `NONE_NOW` | nothing fails now, and the driver still does not serve the key: an unread proof is read again at the key's next use, another key when the next session with the card begins |

**Nothing in the answer is accepted.** The call only reads: no secret, no command that changes the card. Whatever the host concludes, the driver does not serve the key, and there is no way to tell it to. A key that the driver serves is refused (`served`): `KeyStoreService.Attest` gives its attestation. The host's rule decides this call by its own verb.

A host checks with [pivattest](../../pivattest/README.md) and its own list (`NewVerifierFromPEM`), and compares the serial, the slot, the policies and the public key itself.

It is a call of its own, not more fields of `Describe`: `Describe` reads 24 slots and makes no attestation, and a rule that allows it does not thereby hand out certificates that nothing has accepted.

### Which layer of the certificate object the host sees

A certificate object is wrapped twice on the card:

```text
PUT DATA   5C 03 <object id>   53 <length> {  70 <length> <the host's octets>   71 01 00   FE 00  }
```

- **The host sees the value of the tag 70, and nothing else.** `WriteCertificate` takes those octets and `ReadCertificate` returns the same octets. The driver adds and removes `53`, `70`, `71` and `FE`.
- **The driver checks the size only:** 1 to 3054 octets. It does not read them as a certificate, so a placeholder can be anything. Other tools do read them: they show an error for a slot whose octets are not an X.509 certificate.
- **A slot needs no key** to hold an object. A host may write a placeholder before `MakeKey`, so that another tool does not take the slot for empty. For the driver the slot stays empty: only a key occupies it. `MakeKey` and `Ensure` make the key there and leave the object as it is; the host replaces it with `replace` when it has the certificate. Whether a given tool heeds the object is that tool's matter.
- An object that another tool wrote compressed, or in another shape, is refused by `ReadCertificate` (`certificate`). It still counts as an object, so `WriteCertificate` needs `replace` or `remove`.
- Removing writes an empty `53 00`, as the vendor's library does. The objects of the card other than the 24 of the key slots cannot be named.

## Refusals

Each refusal of a request that was read is a Connect error with two details: `atoom.common.v1alpha1.Refusal` (a reason and the path of a field, as on [the key port](../../docs/key-port.md#refusals)) and `CardOutcome` ([below](#what-became-of-the-card)).

| Reason | Code | When |
| --- | --- | --- |
| `caller` | `permission_denied` | the host's rule refused the call |
| `slot` | `invalid_argument` | not one of the 24 key slots, in two lower-case hex digits (f9 is none); for `ReadUnacceptedAttestation`, also a slot of no declared purpose |
| `served` | `failed_precondition` | `ReadUnacceptedAttestation` of a key that the driver serves |
| `purpose` | `invalid_argument` | `MakeKey` of a purpose that the host did not declare |
| `value` | `invalid_argument`, `failed_precondition` | a new PIN, PUK or management key that the driver does not take, or a new PIN or PUK that the card does not take |
| `pin`, `puk` | `invalid_argument`, `permission_denied` | the current value has a wrong length, or the card refused it; `tries_left` says what is left |
| `pin_retries`, `puk_retries` | `failed_precondition` | one try is left, or the card does not say how many, and the request does not allow the last one |
| `pin_blocked`, `puk_blocked` | `failed_precondition` | no try is left |
| `pin_not_blocked` | `failed_precondition` | `UnblockPin` while the PIN has a try left |
| `management_key` | `invalid_argument`, `permission_denied` | the value is not 24 octets, or it is wrong on a card whose key needs no touch |
| `management_key_or_touch` | `failed_precondition` | it is wrong, or nobody touched the card; `waited_ms` says how long the card took |
| `management_key_type` | `failed_precondition` | the management key of the card is not AES-192 |
| `occupied` | `already_exists` | the slot holds a key (`MakeKey`) or a certificate object (`WriteCertificate`) |
| `absent` | `not_found` | the slot holds no key (`DeleteKey`, `ReadUnacceptedAttestation`) or no certificate object |
| `expected_key` | `invalid_argument`, `failed_precondition` | no expected key was given, or the slot holds another |
| `certificate` | `invalid_argument`, `failed_precondition` | the octets do not fit, or the object of the card is not of the plain form |
| `firmware` | `failed_precondition` | the card does not know the command |
| `attestation` | `failed_precondition` | `MakeKey` made a key whose attestation the driver does not accept: the slot holds it, and it is not served |
| `attestation_unread` | `unavailable` | `MakeKey` made a key whose attestation the card did not give: the slot holds it, and it is served once the attestation is read |
| `memory` | `failed_precondition` | a secret cannot be held in locked memory |
| `busy`, `canceled` | `resource_exhausted`, `canceled` | the queue is full; the caller went before the command was sent |
| `card`, `interface_busy` | `unavailable` | the card is gone, the transport failed, or the card began an answer to a command and broke it off; another process holds the reader |
| `store` | `internal` | the card gave a status word that the call has no reason for; the journal names it |

## What became of the card

`CardOutcome.change` is one of three:

| Change | What it means | What the host does |
| --- | --- | --- |
| `NOT_SENT` | no command that changes the card was sent | repeats the call when it wants |
| `ANSWERED` | the card answered; exactly `parts` changed, often none, or only a counter of tries | reads the reason |
| `UNKNOWN` | the command was given to the reader and no usable answer came: each of `parts` is as before the call or as after it | reads the card back first, with the last column of [the calls](#the-calls) |

- **Nothing is repeated.** One call sends the command that changes the card at most once.
- **A card pulled out or a lost transport ends the session.** The PIN and the management key are wiped, and the driver is locked. The next call finds the card again by its serial. A card with another serial gets the commands of the search and nothing else.
- **`UNKNOWN` is wide on purpose.** A card pulled out just before it took the command and one pulled out just after look the same to the driver. So do all failures after the card began its answer with `61xx`, a status word that would refuse the command included.
- **`ANSWERED` with the part `KEY`** is a refusal of `MakeKey` after the card made the key: the attestation is wrong (`attestation`), it could not be read (`attestation_unread`), or the card went before it could be read (`card`). In the last two cases the key is adopted later, when its attestation is read.
- **No answer at all.** A remote caller whose own connection broke has no detail. It treats the call as `UNKNOWN`, with all the parts of that call.
- **What `Describe` cannot tell:** after an `UNKNOWN` change from one PIN or PUK to another, both not factory values, it does not say which one is on the card. Trying the new value with `CheckPuk` (a PUK) or `Unlock` (a PIN), then the old one, tells, and a wrong guess costs a try.

## One card, one session

The key port and the card service of one `Service` share one claimed USB interface, one session, one queue (`Options.Queue`) and one token for the card. A call holds the token from its first command to its last, so no call of either service comes between two commands of another. The interface is claimed for the process: another process gets `interface_busy`.

After a call that sent a secret, the driver powers the card on anew and selects PIV. This ends the PIN verification and the authentication of the management key, so no later call can use them. Selecting PIV again without it would not do: SP 800-73-4 part 2 (section 3.1.1) leaves the security status as it is when the selected application is selected again.

A PIN that `Unlock` gave stays held through the calls of the card service, and the driver sends it to the card again when a key needs it. `ChangePin` and `UnblockPin` wipe it, and so does a `ChangePin` that the card refused: the driver is locked until the next `Unlock`. Before the driver sends a held PIN it reads the counter, and wipes the PIN instead (`pin_retries`, `pin_blocked`) when one try or none is left. `DeleteKey` takes the key off the key port at once.

### Closing, and the card's other applications

`Service.Close` releases the USB interface before it returns: the same process may claim it at once, for example to open the card's OpenPGP application.

- **It waits** for the call that is on the card, a wait for a touch included (up to `Options.TouchTimeout`), and may let the calls already queued run first. A call that comes after is refused (`card`) and claims nothing.
- **It does not power the card off** and selects nothing. It ends a PIN verification; the management key is not left authenticated by any call. The next user powers the card on and selects its own application.
- **Nothing keeps the interface for the host** between `Close` and the next claim: another process, such as a smart-card service, may take it.

The simulated transport shows the order: claim refused while the driver runs, free when `Close` has returned. What it cannot show is in [what is not confirmed](#what-is-not-confirmed).

## Touch and a caller that goes

A management key with touch needs one touch per call: at its authentication, before the command that changes the card.

- **The driver waits for the card,** up to `Options.TouchTimeout` (30 s). Other calls wait in the queue. The driver cannot stop a card that waits.
- **Nobody touches it:** the card gives up by itself, and the call is refused with `management_key_or_touch`, `NOT_SENT` and `waited_ms`. The session goes on.
- **One reason for two causes.** The card answers `6982` to a wrong key and to a missing touch. On older cards with a touch key, a wrong key was refused after about 2.7 s in one run, and a missing touch after about 15 s ([research](../../yubikeypiv/docs/research/yubikey-piv-pin-touch-and-reset-2026-11-13.md)). [Record 0026](../../../docs/decisions/0026-one-yubikey-driver-over-direct-usb.md) keeps one reason until this is measured at firmware 5.7 or later. Until then a person reads `waited_ms`.
- **The caller goes** (a cancelled context or a deadline): a call in the queue leaves it. A call that waits for a touch goes on until the card answers, and then sends nothing more: `canceled`, `NOT_SENT`. Once the command that changes the card is sent, the driver waits for its answer whatever the caller does.

## Secrets

- **In memory.** Each PIN, PUK and management key of a call is copied to a page of its own that is locked in RAM and left out of core dumps ([record 0049](../../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)), and the page is wiped and given back when the call ends. Without locked memory the call is refused (`memory`). The slices of a request are cleared as soon as they are copied; those of a Go caller are the caller's.
- **The way to the card,** from that page: the block of two values or the data of SET MANAGEMENT KEY (cleared), the command APDU (made at its full size, so that no grown copy is left; cleared), the message buffer of the CCID reader (cleared), and the ioctl that hands that buffer to the kernel.
- **What the driver cannot wipe,** on both paths:
  - the key schedule of AES for the authentication of the management key (`CheckManagementKey`, `SetManagementKey` with the current key, `MakeKey`, `DeleteKey`, `WriteCertificate`): Go's `crypto/aes` keeps it on the heap, **its first words are the key itself**, and nothing clears it; it stays until the memory is used again;
  - what the kernel copies of a USB transfer, and what the host controller and the reader hold;
  - copies that the Go runtime or the processor makes: a stack that moves while a short buffer is on it, registers.
- **The heap is not locked by the driver.** The command buffers and the key schedule are on the Go heap, so a host locks and hardens its process with `harden.Process`.
- **Through the handler, also:** the buffers of HTTP, TLS, Connect and Protobuf that read a request are not wiped. A host that has the secrets in its own locked memory uses [the calls in Go](#the-calls-in-go), which make none of these.
- **In no text.** No error, log line or detail holds a secret or a piece of one. The fields are marked `debug_redact`. Do not print a request with `%v`: Go's Protobuf does not follow that mark.

## What is never sent

No request can lead to one of these, and `TestNoCallSendsAForbiddenCommand` holds the driver to it:

- the reset of the application (`FB`), the setting of the number of tries (`FA`) or the import of a key (`FE`);
- a write of any kind to the attestation slot f9: its key cannot be replaced, moved or deleted, nor its certificate;
- a configuration lock: it belongs to the management application of the card, and the driver never selects that;
- a management key kept on the card: other tools store one in the objects `5FC109` and `5FFF00`, and the driver writes only the certificate objects of the key slots;
- a management key without touch, or of another type than AES-192.

A card whose PIN and PUK are both blocked can only be reset, with another tool. All its keys go with that.

## The commands and their sources

Read on 2026-12-25. "SDK" is Yubico's .NET SDK user's manual, "yubikit" is the library of [yubikey-manager 5.8.0](https://github.com/Yubico/yubikey-manager/tree/5.8.0), and "the standard" is [NIST SP 800-73-4](https://nvlpubs.nist.gov/nistpubs/SpecialPublications/NIST.SP.800-73-4.pdf), part 2.

| Command | Octets | Status words the driver reads | Source |
| --- | --- | --- | --- |
| GET METADATA | `00 F7 00 <slot, 80, 81 or 9B>` | `9000`; `6A88` or `6A82`: no key | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/metadata.html); the page names no status word for an empty slot: `6A88` was measured at firmware 5.8.0 |
| VERIFY, empty | `00 20 00 80` | `63Cx`: x tries left; `6983` | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/verify.html); the standard |
| CHANGE REFERENCE DATA | `00 24 00 <80 or 81> 10 <old> <new>`, each padded with `FF` to 8 | `9000`; `63Cx`; `6983`; `6985`: the new value breaks a rule of the card | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/change-ref.html) |
| RESET RETRY COUNTER | `00 2C 00 80 10 <PUK> <new PIN>` | the same, for the PUK | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/reset-retry.html) |
| GENERAL AUTHENTICATE with the management key | `00 87 0A 9B ...`, in two steps, each side proving the key | `9000`; `6982` | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/auth-mgmt.html), which does not mention the touch |
| SET MANAGEMENT KEY | `00 FF FF FE 1B 0A 9B 18 <key>`; `FE` asks for touch | `9000`; `6982` | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/set-mgmt-key.html) |
| GENERATE ASYMMETRIC | `00 47 00 <slot> ... AC { 80, AA, AB }` | `9000`; `6982` | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/generate-pair.html) |
| DELETE KEY | `00 F6 FF <slot>` | `9000`; `6982`; `6D00` | [PIV extensions](https://developers.yubico.com/PIV/Introduction/Yubico_extensions.html); [technical manual](https://docs.yubico.com/hardware/yubikey/yk-tech-manual/yk5-apps-piv.html) |
| PUT DATA | `00 DB 3F FF`, parts before the last with `10` | `9000`; `6982`; `6A84`: no room | [SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/apdu/put-data.html); the standard, section 3.3.1 |

- **The values of the policies** (PIN 1 never, 2 once, 3 always; touch 1 never, 2 always, 3 cached), of the origin and of the algorithms are those of the metadata page. The numbers of RSA-3072, RSA-4096, Ed25519 and X25519 are from yubikit.
- **The default tries** are 3 for the PIN and for the PUK, and a blocked PUK cannot be unblocked ([SDK](https://docs.yubico.com/yesdk/users-manual/application-piv/pin-puk-mgmt-key.html)). The driver uses the numbers that the card states.
- **3054 octets** for a certificate comes from the buffer of the vendor's library [ykpiv](https://github.com/Yubico/yubico-piv-tool) (`internal.h`). It is a limit of that library and not a stated limit of the card.

## What is not confirmed

No public source settles these. The driver is written so that each stays safe if the guess is wrong. The last column says what the hand test showed on firmware 5.8.0; another firmware may differ.

| Assumption | Why it matters | |
| --- | --- | --- |
| a power cycle over the reader (`IccPowerOn`) ends the authentication of the management key | nothing after a call can use it. For the PIN it was measured | yes |
| `6982` for a wrong management key with touch, and how long each of the two causes takes | whether `management_key_or_touch` can become two reasons | `6982` for both. No touch: after 14.5 s. A wrong key: when the person touches, 5.1 s in this run. So only a refusal well before 14 s says that the key is wrong, and a late touch looks like none |
| whether a wrong management key asks for a touch at all | what the person is told | yes: the card blinks and refuses after the touch |
| the "factory" answer is about the value, or only about whether it was ever changed | a host that reads "factory" after the values are set back | about the value: it says "factory" again for the PIN, the PUK and the management key |
| whether `UnblockPin` also restores the tries of the PUK | the number that `Describe` shows; the standard leaves it open | yes: two tries before the call, three after it |
| whether a refused new value (`6985`) spends a try | the driver reads the counter again and reports it | not tested |
| DELETE KEY works from 5.7.0: the vendor's library says 5.7.0, its technical manual 5.7.4 | the reason `firmware` on 5.7.0 to 5.7.3 | needs such a card |
| the card takes an object of 3063 octets | the largest certificate | yes, and gives it back unchanged |
| the certificate object stays when the key is deleted | the host removes it with a call of its own | not tested |
| the card makes a key in a slot that holds an object, and leaves the object | a placeholder before `MakeKey` | yes |
| after `Close`, the card's other applications open at once, with no power cycle or pause between | a host that goes on to OpenPGP | not tested |
| a card takes a PUK as its own new value (CHANGE REFERENCE DATA with new = old), the factory PUK included, and gives the tries back | `CheckPuk` rests on it | yes for the factory PUK: it stays "factory", a wrong value leaves 2 of 3 tries, the right one brings back 3. **Open:** a PUK that is not the factory one. A card with a PIN-complexity setting may refuse (`value`) |
| whether a card that refuses a new value (`6985`) has checked the old one first | what a `value` refusal of `CheckPuk` proves | not tested: the driver says it proves nothing |

## The hand test

`TestRealCardService` (`realcard_service_test.go`, build tag `atoom_card`) runs the calls against a real card in factory state with slot 95 empty. It passed on firmware 5.8.0 on 2026-12-25, in 47 seconds with eight touches. **Its `CheckPuk` steps were added after that run and have not run on a real card;** those of `TestRealCardPukTries`, below, have. It needs a person at the card, who follows what it prints. The first touch comes after two or three seconds, and the card waits about 14 seconds for each; a missed one ends the test, which then sets the factory values back:

```sh
cd key/yubikey
ATOOM_YUBIKEY_SERIAL=<serial> ATOOM_YUBIKEY_SETUP=1 go test -tags atoom_card -count=1 -v -run 'TestRealCardService$' .
```

`TestRealCardPukTries` is a smaller one that nobody has to attend: it changes the PIN, checks the PUK, spends a try of it twice, blocks the PIN and unblocks it, with no management key and no key slot. It runs with `ATOOM_YUBIKEY_PUK_TRIES=1` in place of `ATOOM_YUBIKEY_SETUP=1`, and it passed on the same card on 2026-12-25, with its `CheckPuk` steps.

- **What it leaves:** the factory PIN, PUK and management key without touch, and slot 95 with no key and no certificate object, also when a step fails. A card with firmware 5.8.0 then says "factory" for them again; another firmware may not.
- **When the test itself is stopped** (the process killed, the card pulled out), the card holds the values that the test declares as constants: PIN `7391-pin`, PUK `8264-puk` and the management key `hostKey`. Use a card that holds nothing of value.
