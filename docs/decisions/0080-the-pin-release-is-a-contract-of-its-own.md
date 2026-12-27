# 0080. The PIN release is a contract of its own

Status: accepted, 2026-12-27 (the owner's decision). Partly superseded by [0084](0084-the-driver-makes-the-request-id.md): section 3, the caller cannot give the request id. Built in `key/yubikeypiv` and `key/yubikey`, not released. It changes the key port ([key-port.md](../../key/docs/key-port.md)) and takes back, for three calls, a road not taken in [0002](0002-ports-and-drivers-over-connectrpc.md).

## Context

`KeyStoreService` has 14 calls. Three of them are the PIN release between boards: `BeginPinRelease`, `SealPin` and `FinishPinRelease`. They came with the first consumer and carry its words: its record number, "KeyPlan", "boundary".

Three things changed.

- **A product serves the key contract to several clients.** These calls are for one carrier and never for a client that wants a signature. As one service, the host needs a rule for each call. As a service of its own, it is mounted on one socket and not on the others.
- **The key contract gets a promise** ([0079](0079-the-key-and-seal-contracts-do-not-break.md)). What does not belong in it should leave before.
- **The release is to be built for a second card driver,** `key/yubikey`. It should be built once, in its final form.

Unlocking and the setup of a card already have services of their own (`UnlockService`, and `CardService` of `atoom.key.card.v1alpha1`).

## Decision

### 1. A package of its own

**`atoom.key.pinrelease.v1alpha1`, `PinReleaseService`, with three calls: `Begin`, `Seal` and `Finish`.** The three calls leave `KeyStoreService`. The new package is not in the core of 0079: its calls join a carrier and a driver that come from one build.

| Call | Request | Answer |
| --- | --- | --- |
| `Begin` | the request id, or none: then the driver makes it | the one-time public key, the text of the request, its signature |
| `Seal` | the text of the request, its signature | the text of the answer, its signature |
| `Finish` | the text of the answer, its signature | nothing: the card took the PIN |

### 2. What stays in the key contract

- **`Attest` and `VerifyAttestation`.** A client of a key service asks for the attestation of its own key.
- **The four calls of the root layer.** The seal block uses `Decrypt`, and the key service of a cloud answers all four. Moving them would break more users than it helps.
- **`UnlockService`,** which is a service of its own already.

### 3. The driver checks the other board itself

**The caller's word alone releases nothing.** Before it seals or opens, the driver checks the signature of the other board with a key that its **host** names, from the host's own source. The caller only carries texts.

The field `key_plan` goes. It let the caller hand in the document that lists the keys, which the host then had to compare with its own. The hook of the driver loses that argument and becomes `PeerKey(ctx, node)`. A host that has no list releases nothing.

**A second hook, `Allow(ctx, request)`, runs in `Seal`** after the signature of the request is proven and before the PIN is sealed. It gets what the driver read from the proven text: the node, the request id, its time and the group. A refusal seals nothing.

- `PeerKey` comes before the signature is checked, because it names the key for that check. A host can refuse a board there that is no longer active, and nothing else.
- The age of a request and "answered before" are judged in `Allow`. Judged earlier, a carrier could use up ids with false texts.
- A driver whose host sets no `Allow` does not start with the PIN release on. What a host cannot see from there, such as an id answered before a restart, its carrier checks before the call.
- `Finish` needs no second hook: the driver holds the request that the answer must belong to.

**The request id may be left empty,** and the driver then makes it, in the same form. **The id carries the time of the request** (UUIDv7, `NewID` of key/pinrelease), and `Allow` gets this time as a field of its own, so that no host reads it out of the id. A host that does not trust its carrier refuses an id that the carrier chose.

### 4. The texts and the seal do not change

The texts of request and answer, the domains of their signatures and the seal of the PIN (P-384, HKDF-SHA384, AES-256-GCM) stay **byte for byte** as [key/pinrelease](../../key/pinrelease/README.md) has them. Boards are updated one at a time, so an old and a new board must release to each other. If a later record gives them a new form, the old one is accepted for a stated time only (0079, section 2). The words of the texts stay too, also where the contract now uses a general one.

Test vectors for both texts and for the seal are kept in that package and are never edited (0079, section 2).

### 5. How a caller sees that there is no such service

**A driver without a PIN does not mount the service.** A call is then answered `unimplemented` with no `Refusal` detail. Every refusal of a driver that has the service carries the detail, so the two cannot be mistaken. `Capabilities` gets no field for it: an older driver could not fill it in.

The software driver, which refuses the three calls with `unlocked` or `no_pin` today, stops serving them.

### 6. The words

The comments of the contract name no product, no record of a product and no document of one. "Node" stays; "boundary" becomes "group" in the prose.

**The refusal words stay, but for one,** and a test holds the list:

| Word | When |
| --- | --- |
| `unlocked` | `Begin`: the driver holds a PIN already |
| `locked`, `no_pin` | `Seal`: the driver holds no PIN to give |
| `one_time_key`, `sealed` | `Finish`: no request is open, or the sealed PIN does not open |
| `pin_refused` | the card refused a released PIN before: a person unlocks the board |
| `request_text`, `answer_text` | the text is not of the form, or not for this board or this request |
| `signature` | the signature does not verify with the other board's key |
| `peer` | the other board is this one, or the host lists no key for it |
| `boundary` | the text is of another group. The word stays, because it is the name in the signed text |
| **`peer_keys`**, was `key_plan` | the host's own list of keys is missing or refused |
| `refused`, new | the host's `Allow` said no |

### 7. The way there

One release does it, for `key/yubikeypiv` and `key/yubikey` together, and the changelog names the break. There are no old calls beside the new ones: the only user has the carrier and the driver in one build and asked for none. `proto-breaking.sh` can leave out a removed module today, not removed calls, so this release needs one named exception there. It is the last one for the key package.

The changelog line of the break names what a carrier must change: a driver without a PIN answered `unlocked` or `no_pin` and now answers `unimplemented`, which a carrier reads as "nothing to do"; and `key_plan` is `peer_keys`.

## Consequences

- A host serves signing and the PIN release on different sockets, to different users, with no rule per call.
- Consumers that implement or fake `KeyStoreService` have three methods fewer. `key/route`, the kit and the drivers change with it.
- The kit gets a part of its own for the release, and a case that a driver without a PIN answers `unimplemented`.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| Leave the calls, and filter in the host | no break | every host that serves clients writes the same filter, and a new call would be open until somebody thinks of it |
| Move every call that not all drivers have | the key service would be the common set | breaks the seal block and every user of a cloud key service, for a tidier list |
| Keep `key_plan`, unused | no change of messages | a field that a caller fills and nobody trusts invites a host to trust it |
| Old and new calls side by side for a while | a softer change | nobody needs it |
