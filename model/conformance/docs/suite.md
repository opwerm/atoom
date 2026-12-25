# The cases of the model suite

The rules are on the [port's page](../../docs/model-port.md). "One request" means that the stand-in got exactly one; "nothing sent" means that it got none and the refusal has no `Attempt`.

| Case | What it holds |
| --- | --- |
| `capabilities_are_set_and_the_same_twice` | engine, limits, `build`, data flow, picture types, price; the same answer twice |
| `an_answer_names_engine_build_usage_and_cost` | the engine with the instructions version, the build, tokens, reasoning tokens, the cost from the price; unknown counts stay unset |
| `an_answer_fits_its_schema` | the schema reaches the service; the answer is written again without space |
| `instructions_go_apart_from_the_material` | one system message with the instructions alone; no tools; the token limit |
| `material_arrives_in_order` | texts and pictures in the order of the task |
| `pictures_leave_upright_and_without_metadata` | EXIF orientation applied; no EXIF, comment, text chunk or appended bytes |
| `pictures_are_shrunk_and_never_enlarged` | `picture_side` below, above and 0; `shrunk` |
| `each_ending_has_its_outcome` | cut, filtered, refused, unknown ending, empty text, broken and wrong JSON; one request and an `Attempt` |
| `each_error_of_the_service_has_its_outcome` | 429 with and without `Retry-After`, 401, 403, 404, input too long, 413, 500, a loading 503, no answer in the body; one request; zero tokens where no model ran, and no count where the service failed |
| `no_redirect_is_followed` | `engine`, one request |
| `a_stalled_service_ends_in_slow` | `slow` after the wall time |
| `a_caller_that_goes_away_closes_the_request` | the request to the service is closed |
| `a_call_while_every_place_is_taken_is_busy` | `busy`, nothing sent |
| `a_wrong_request_is_refused_and_nothing_is_sent` | wrong streams, sizes and fields: `schema` |
| `a_wrong_schema_is_refused_and_nothing_is_sent` | schemas outside the port's part: `schema` |
| `a_wider_reach_than_allowed_is_refused` | `reach`, nothing sent. Skipped for reach `machine` |
| `a_region_that_is_not_allowed_is_refused` | a hosted driver: `reach`; another driver ignores the list |
| `one_over_each_limit_is_refused` | tokens, text bytes, answer bytes, pictures, picture bytes, huge dimensions, and a response of the service far over what an answer can take: `bound` |
| `a_picture_that_is_none_is_refused` | `kind` or `broken` |
| `no_refusal_holds_a_word_of_the_input` | also when the service puts the input into its error |
| `an_answer_holds_no_control_characters` | also not behind a JSON escape |
| `the_credential_is_sent` | the bearer token the run names, or none |
| `a_good_question_works_after_all` | the driver still works |
