# The cases of the describe suite

The rules the cases hold a driver to are on the [port's page](../../docs/describe-port.md). A good picture is tried again while the driver says `busy` (10 s by default). No refusal of these cases may have an `Attempt`: none of the wrong requests may reach a model.

| Case | What it holds |
| --- | --- |
| `capabilities_are_set` | JPEG and PNG, languages, engine with model and instructions, `generated`, `build`, reach, every limit |
| `a_picture_is_described` | a PNG and a JPEG: a description with no control character, the engine and build of `Capabilities`, a usage, the first language, no `hints_given`, no `shrunk` |
| `an_answer_that_had_hints_says_so` | `hints_given` |
| `a_large_picture_is_shrunk_and_the_answer_says_so` | a picture over `send_pixels_side`: `shrunk` (skipped when no such picture fits the other limits) |
| `a_wrong_stream_is_schema` | no message, a chunk first, an empty message, two sources, fewer or more bytes than `size`, no reach, no media type |
| `a_wrong_kind_is_kind` | a type that is not taken, an empty picture, bytes that are no picture, a language that is not listed |
| `a_broken_picture_is_broken` | half a PNG |
| `over_a_limit_is_bound` | a `size` over `picture_bytes` before any byte, a header that claims too many pixels, hints over 1 KiB |
| `a_wider_reach_than_allowed_is_refused` | `reach` (skipped for a driver of the machine) |
| `a_call_while_every_place_is_taken_is_busy` | with every place held by an open upload, one more is `busy`; then a good one works (skipped over 8 places) |
| `a_call_that_is_given_up_leaves_the_driver_working` | calls cancelled after the source, more than the places |
| `a_refusal_holds_nothing_of_the_request` | a marker in the bytes, the hints, the language and the media type is in no refusal |

`describe-conformance` adds two checks of its own: a malformed request is not echoed, and a name that the contract does not declare is refused (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)): a driver behind a host that switched the rule off does not pass.

What the model does (`declined`, `unfit`, `cut`, `slow`, `quota`, `denied`, `engine`) cannot be ordered through the contract. A driver's own tests hold it.
