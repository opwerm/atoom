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

## How the kit knows where a call is

A kit sees a driver from outside, and a sleep proves nothing on a busy machine. The four cases from `a_call_cancelled_while_bytes_are_sent` to `many_calls_at_once_answer_or_say_busy` therefore use the one thing a driver shows: **with its places held it says `busy`**.

- They open uploads until a further file is told `busy`, and go on only then. A driver that never says `busy` fails all four.
- To see that a cancelled call is over, they hold all other places: a further file is read only once the cancelled call's place is free. Two files are read then, so that what a driver does wrong as it frees the place shows.
- They wait up to 15 s (or `--busy-wait`, when longer) for a driver to reach a state or to leave it. A slow machine costs time and no verdict.

Three things stay open:

- **That the engine runs cannot be seen from outside.** The case cancels at ten points over the life of a call. A fault that shows only when the cancellation meets a very short part of that life can be missed.
- **A driver with more than 64 places is not filled.** For it these cases give the driver 100 ms where they would see it busy, and can miss a fault.
- **A driver that fails only on one very long page is not caught.** The kit spreads its long texts over the pages of a file, about 64 KiB on each, so that a driver is judged with its default settings. A driver tests one long page itself.

`convert-conformance` adds one check of its own: a malformed request is not echoed.

`slow`, `killed` and `engine` cannot be ordered through the contract. A driver's own tests hold them, and its isolation tests.
