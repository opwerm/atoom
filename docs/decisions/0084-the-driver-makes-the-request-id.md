# 0084. The driver makes the id of a PIN release request

Status: accepted, 2026-12-27 (the owner's decision). Partly supersedes [0080](0080-the-pin-release-is-a-contract-of-its-own.md), section 3, in one point: the caller cannot give the request id. It also says what the host's rule gets besides what 0080 lists.

## Context

0080 let the caller of `Begin` give the id of the request, or leave it empty so that the driver makes it, and said that a host which does not trust its carrier refuses an id that the carrier chose. The signed text of a request does not say who made its id. So the releasing host cannot tell the two apart, and the sentence cannot be kept. The id carries the time of the request, which the host's rule reads: whoever chooses the id chooses that time.

The first user of the release showed a second thing. A carrier whose own write failed asks for `Seal` again with the same text. A host that refuses every id it has answered refuses this too, although nothing new is asked. A host that allows every repeat of an id also allows another text under it, which is another one-time key.

## Decision

1. **`Begin` takes nothing.** `BeginRequest` is empty, and the driver always makes the id, a UUIDv7, with its own clock. The carrier reads the id from the text of the request. Nothing of this was released, so no field is reserved.
2. **The host's rule gets the digest of the text.** `ReleaseRequest` has `RequestSHA384`, the SHA-384 of the request text that the driver verified. A host can allow the same id with the same text again, and refuse the same id with another text as a replay. The driver itself answers a repeated `Seal` when the rule allows it.

## Consequences

- The time of a request is the time of the board that asked, not a choice of the carrier. A board with a wrong clock makes requests that a host with an age rule refuses.
- A carrier that used to name an id to find its own request again takes it from the text that `Begin` answers.
- The kit loses the case of an id that is not a UUIDv7: a caller can no longer send one. A releasing driver still refuses a text whose id is not of that form.
- The texts, the domains of their signatures and the seal do not change.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| Keep the field, and put who made the id into the signed text | the carrier keeps its choice | changes the text, which old and new boards share byte for byte, for a choice nobody uses |
| Keep the field and drop the sentence | no change of the contract | a host would read a time that the carrier chose as if the board had said it |
| The driver remembers the ids it answered and refuses another text itself | no work for the host | the driver keeps no record of requests across a restart, and the age and replay rules are the host's (0080, section 3) |
