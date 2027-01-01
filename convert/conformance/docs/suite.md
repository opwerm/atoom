# The cases of the convert suite

The rules the cases hold a driver to are on the [port's page](../../docs/convert-port.md). The cases run for every declared media type. A good file is tried again while the driver says `busy` (10 s by default). **The kit needs a `text_bytes` of at least 1024**: under it, it says so and runs no case.

| Case | What it holds |
| --- | --- |
| `capabilities_are_set_and_the_same_twice` | media types, engine name and version, `input_bytes`, `concurrency`, `text_bytes` (at most 16 MiB) and a build; the same answer twice; the kit can make files of every media type |
| `known_words_are_on_their_places` | known words on the right pages or times, pieces in order, no mark |
| `answers_name_the_engine_and_the_build` | the engine and build of an answer are those of `Capabilities` |
| `a_file_with_nothing_in_it_gives_no_piece` | no piece and no error |
| `never_empty_input` | 0 bytes: `kind` |
| `never_another_kind` | bytes of another kind, and a media type that is not declared: `kind` |
| `never_a_truncated_file` | `broken` or `kind` |
| `never_random_bytes_after_a_good_start` | `broken` or `kind` |
| `never_an_encrypted_file` | `encrypted` |
| `never_over_the_input_limit` | one byte over `input_bytes`: `bound` |
| `one_page_more_than_the_limit_is_input_cut` | `input_cut`; the first pages, and they alone |
| `text_over_the_limit_is_cut` | `text_cut`; valid UTF-8; at most `text_bytes`, and at least half of it |
| `a_long_file_is_converted_from_a_page` | `first_page` 0, 1, 2 and the last. A driver that knows the field echoes the page it read from in every answer, the pages before it are not read, and beyond the file is `schema`; one that answers 0 read from page 1, whatever was asked. A driver with `drawing` knows the field |
| `request_without_a_source_first` | a chunk first, the source after a chunk, no message: `schema` |
| `request_with_two_sources` | `schema` |
| `request_with_no_media_type` | `schema` |
| `request_with_fewer_bytes_than_size` | `schema` |
| `request_with_more_bytes_than_size` | `schema` |
| `text_holds_no_control_characters` | only line feed and tab; no direction control, byte order mark, line or paragraph separator |
| `no_refusal_holds_a_word_of_the_file` | a marker word of a bad file is in no refusal: message, reason, field path, detail, metadata |
| `a_call_cancelled_while_bytes_are_sent` | calls cancelled after the source, half way and before the close, twice each: the driver gives the place up and the next good files work |
| `a_call_cancelled_while_the_engine_runs` | calls cancelled after the close, at points spread over the time such a call takes: the driver gives the place up and the next good files work |
| `a_stalled_upload_frees_its_place` | hosts that fill the places, send half of a file and stop, with a timeout of 2 s (more on a slow machine): a good file works after it |
| `many_calls_at_once_answer_or_say_busy` | with every place held by an open upload, further calls give answers or `busy` |
| `a_good_file_works_after_every_bad_file` | each bad file, then a good one |
| `a_large_answer_arrives_whole` | more than 4 MiB of text, the client's limit raised (only when `text_bytes` allows it) |
| `a_file_is_not_sent_further_than_allowed` | a driver that leaves its machine refuses a source with no reach or a narrower one (`reach`); skipped for a driver that stays on its machine or does not say |

## The cases of Draw

For a driver whose `Capabilities` name `drawing` ([pages that are pictures](../../docs/convert-port.md#pages-that-are-pictures)), after the cases above. Its maker is a `Drawable`; a kind of page it cannot make is a `SKIP`.

| Case | What it holds |
| --- | --- |
| `drawing_names_its_limits` | `image/png`; `max_side` 1 to 4096, `pages` 1 to 256, `bytes` 1 to 128 MiB, a `wall_ms` |
| `pages_that_are_pictures_are_marked` | `picture_pages` and `picture_text_pages` exactly: a scan, a scan with a long text, a scan with a short one; text, an empty page, lines and a small picture in neither |
| `each_page_asked_is_drawn_once_in_order` | an answer covers a first part of the pages asked; a PNG of the side asked, its width and height; upright; the engine and build of `Capabilities`; within `drawing.bytes`; the default side within `max_side` |
| `a_page_is_drawn_as_a_viewer_shows_it` | a page that turns its scan is upright; a stamp over a picture is drawn; white behind transparency |
| `a_blank_page_is_named_and_not_sent` | an empty page and a white picture: `blank_pages` |
| `a_picture_that_cannot_be_decoded_fails_its_page` | `failed_pages` with `picture`; the other pages are drawn |
| `a_very_large_page_is_drawn_small` | a page of some metres is a picture of the side asked |
| `a_picture_too_large_to_decode_ends_the_answer` | first asked: `bound`; after a good page: an answer that ends before it |
| `a_draw_request_that_is_not_right` | no page, page 0, beyond the file, twice, not rising, too many, a side too long, a `first_page`, no media type, a wrong size, no source first, two sources: `schema` |
| `never_a_draw_of_a_bad_file` | another kind, truncated, garbled, encrypted, empty, over the input limit: as for `Convert` |
| `no_refusal_of_draw_holds_a_word_of_the_file` | as for `Convert` |
| `a_draw_is_not_sent_further_than_allowed` | as for `Convert`; skipped for a driver that stays on its machine |
| `a_draw_cancelled_while_bytes_are_sent` | with every place held, cancelled: the places are free again |
| `a_draw_cancelled_while_the_engine_draws` | calls cancelled after the close, at points spread over the time such a call takes: the driver gives the place up and draws again |
| `a_stalled_draw_upload_frees_its_place` | as for `Convert` |
| `many_draws_at_once_answer_or_say_busy` | answers or `busy` |

Not held by these cases: `marks_cut` (more than 8,192 marked pages: a file of that many pages is a driver's own test).

## How the kit knows where a call is

A kit sees a driver from outside, and a sleep proves nothing on a busy machine. The four cases from `a_call_cancelled_while_bytes_are_sent` to `many_calls_at_once_answer_or_say_busy` therefore use the one thing a driver shows: **with its places held it says `busy`**.

- They open uploads until a further file is told `busy`, and go on only then. A driver that never says `busy` fails all four.
- To see that a cancelled call is over, they hold all other places: a further file is read only once the cancelled call's place is free. Two files are read then, so that what a driver does wrong as it frees the place shows.
- They wait up to 15 s (or `--busy-wait`, when longer) for a driver to reach a state or to leave it. A slow machine costs time and no verdict.

Three things stay open:

- **That the engine runs cannot be seen from outside.** The case cancels at ten points over the life of a call. A fault that shows only when the cancellation meets a very short part of that life can be missed.
- **A driver with more than 64 places is not filled.** For it these cases give the driver 100 ms where they would see it busy, and can miss a fault.
- **A driver that fails only on one very long page is not caught.** The kit spreads its long texts over the pages of a file, about 64 KiB on each, so that a driver is judged with its default settings. A driver tests one long page itself.

`convert-conformance` adds two checks of its own: a malformed request is not echoed, and a name that the contract does not declare is refused (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)): a driver behind a host that switched the rule off does not pass.

`slow`, `killed` and `engine` cannot be ordered through the contract. A driver's own tests hold them, and its isolation tests.
