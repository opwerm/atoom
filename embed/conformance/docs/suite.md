# The cases of the embed suite

The rules the cases hold a driver to are on the [port's page](../../docs/embed-port.md). The kit sends one call first, and one picture where the driver takes pictures, so that `space_check` and `picture_check` say what the server gave. A good call is tried again while the driver says `busy` (10 s by default). No refusal of these cases may have an `Attempt`, except the denial after a failed check.

| Case | What it holds |
| --- | --- |
| `capabilities_are_set` | engine, `build`, the form of `space`, `dimensions`, reach, every limit of texts but `text_tokens`, a `space_check` that is not failed; all that is said of pictures, or nothing |
| `vectors_have_the_form` | for both roles: `dimensions` values of length 1, the `space`, engine and build of `Capabilities`, a usage |
| `item_i_belongs_to_text_i` | the same text twice, alone and among others in two orders: its own vector (cosine at least 0.99: a compressed model does not repeat itself exactly, and was measured at 0.995 and above) |
| `an_empty_text_is_broken_in_its_item` | `broken` in its item, the others have their vectors |
| `a_text_over_a_limit_is_bound_in_its_item` | over `text_bytes`, and over `text_tokens` where the driver counts: `bound` in its item |
| `nothing_is_cut` | two texts of ordinary words near the largest the driver takes (under `text_tokens` where it counts) that differ in their last word: their vectors differ (cosine at most 0.99999; skipped when the driver takes no such text) |
| `a_call_over_a_limit_is_bound` | one text over `texts`, a byte over `call_bytes` |
| `a_wrong_request_is_schema` | no texts, no role, no reach; a role that the enum does not declare is `invalid_argument` `unknown_name` |
| `a_wider_reach_than_allowed_is_refused` | `reach`, and other regions for a hosted driver (skipped for a driver of the machine) |
| `a_question_passes_the_bulk_work` | the kit times the largest call of documents and a question, each alone and the faster of two, so that a model loaded at a first call is not counted. Then it sends the question a quarter of the documents' time into another call of them. What the question takes there beyond its time alone is its wait: at most two thirds of what was left of the documents, so a driver that holds it behind them fails, and a question that is slow in itself passes. Two of three such tries decide (skipped when the call of documents takes under 100 ms). A driver whose question takes much longer while documents are embedded, as where both use one processor, or whose time alone varies by as much as the documents take, can fail |
| `a_call_over_the_places_is_busy` | every place of both roles at once, so each has its own; one more of each is `busy` (skipped over 8 places, or when the calls are too short) |
| `a_call_that_is_given_up_leaves_the_driver_working` | calls cancelled, more than the places |
| `a_refusal_holds_nothing_of_the_request` | a marker in the texts is in no refusal |
| `a_failed_space_check_denies_every_call` | only with `--failed-check`: `space_check` failed, and every call `denied` with an `Attempt`, also again and also with nothing to send |

## Pictures

These cases are skipped when `picture_types` is empty. The kit draws its own pictures.

| Case | What it holds |
| --- | --- |
| `a_picture_has_a_vector_of_the_form` | a PNG and a JPEG: `dimensions` values of length 1, the `space`, engine and build of `Capabilities`, a usage, no `shrunk`; the same picture twice, its own vector |
| `a_large_picture_is_made_smaller` | longer than `send_pixels_side`: `shrunk` says the sizes |
| `a_bad_picture_is_refused_in_its_item` | `broken` for no picture, half a picture, 1 by 1 and under 16 pixels high; `bound` for too many pixels; 16 by 16 has a vector |
| `a_picture_over_a_limit_is_bound` | a byte over `picture_bytes` |
| `a_wrong_picture_request_is_schema` | no source, bytes first, two sources, no reach, no or another media type, size 0, too few, too many or no bytes |
| `a_wider_reach_than_allowed_is_refused_for_a_picture` | `reach` (skipped for a driver of the machine) |
| `a_picture_takes_a_place_of_documents` | a picture sent while every place of documents is taken is `busy` |
| `a_refusal_holds_nothing_of_a_picture` | a marker is in no refusal |
| `a_failed_picture_check_denies_pictures_only` | only with `--failed-picture-check`: `picture_check` failed, every picture `denied` with an `Attempt`, texts work |

`a_failed_space_check_denies_every_call` also holds that a picture is `denied`.

`embed-conformance` adds two checks of its own: a malformed request is not echoed, and a name that the contract does not declare is refused (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)). A driver behind a host that switched the rule off does not pass, neither these nor the case of the unknown role.

What the server does (a failed request, loading, quota, another length of vector, a vector of zeros, the wall time) cannot be ordered through the contract. The tests of the library `atoom.id/embed` and a driver's own tests hold it.
