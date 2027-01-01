# The cases of the transcribe suite

The rules the cases hold a driver to are on the [port's page](../../docs/transcribe-port.md). The cases run for every declared media type. A good recording is tried again while the driver says `busy` (10 s by default). **The kit needs a `text_bytes` of at least 1024**: under it, it says so and runs no case.

| Case | What it holds |
| --- | --- |
| `capabilities_are_set_and_the_same_twice` | media types, engine name and version, `input_bytes`, `concurrency`, `text_bytes` (at most 16 MiB) and a build; the same answer twice; the kit can make recordings of every media type |
| `known_words_are_at_their_times` | known words at the right times, segments in order, estimates between 0 and 1, no mark; times of unread speech, when reported, in order, within the recording and at most 1024 |
| `answers_name_the_engine_and_the_build` | the engine and build of an answer are those of `Capabilities`, also when nothing is said |
| `a_recording_without_speech_has_no_segment_and_no_language` | after a recording with words: no segment, no language, no confidence, no time of unread speech and no error, twice |
| `never_empty_input` | 0 bytes: `kind` |
| `never_another_kind` | bytes of another kind, and a media type that is not declared: `kind` |
| `never_a_truncated_file` | `broken`, `kind` or `killed` |
| `never_random_bytes_after_a_good_start` | `broken`, `kind` or `killed` |
| `never_over_the_input_limit` | one byte over `input_bytes`: `bound` |
| `a_recording_over_the_time_limit_is_input_cut` | `input_cut`; the start, and it alone; skipped when the limit is too long for a recording of the kit |
| `text_over_the_limit_is_cut` | `text_cut`; valid UTF-8; at most `text_bytes`, and at least half of it |
| `request_without_a_source_first` | a chunk first, the source after a chunk, no message: `schema` |
| `request_with_two_sources` | `schema` |
| `request_with_no_media_type` | `schema` |
| `request_with_fewer_bytes_than_size` | `schema` |
| `request_with_more_bytes_than_size` | `schema` |
| `text_holds_no_control_characters` | only line feed and tab; no direction control, byte order mark, line or paragraph separator |
| `no_refusal_holds_a_word_of_the_recording` | a marker word of a bad file is in no refusal: message, reason, field path, detail, metadata |
| `a_call_cancelled_while_bytes_are_sent` | calls cancelled after the source, half way and before the close: the driver gives the place up |
| `a_call_cancelled_while_the_engine_runs` | calls cancelled after the close, at points spread over the time such a call takes |
| `a_stalled_upload_frees_its_place` | hosts that fill the places, send half of a file and stop: a good recording works after it |
| `many_calls_at_once_answer_or_say_busy` | with every place held, further calls give answers or `busy` |
| `a_good_file_works_after_every_bad_file` | each bad file, then a good one |
| `a_large_answer_arrives_whole` | more than 4 MiB of text, the client's limit raised (only when `text_bytes` allows it) |
| `a_recording_is_not_sent_further_than_allowed` | a driver that leaves its machine refuses a source with no reach or a narrower one (`reach`); skipped for a driver that stays on its machine or does not say |

The cases that need a place to be held know it as the convert suite does: a driver that says `busy` while its places are held. `transcribe-conformance` adds two checks of its own: a malformed request is not echoed, and a name that the contract does not declare is refused (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)): a driver behind a host that switched the rule off does not pass.

`slow`, `killed` and `engine` cannot be ordered through the contract. A driver's own tests hold them.
