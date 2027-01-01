# The cases of the rerank suite

The rules the cases hold a driver to are on the [port's page](../../docs/rerank-port.md). The kit sends one call first, so that `score_check` says what the server gave. A good call is tried again while the driver says `busy` (10 s by default). No refusal of these cases may have an `Attempt`, except the denial after a failed check and a question over `pair_tokens`.

Two scores of one pair are the same when they differ by at most a hundredth of the spread of the scores of an answer, and at least 0.001: no range of a score is promised.

| Case | What it holds |
| --- | --- |
| `capabilities_are_set` | engine, `build`, reach, every limit but `pair_tokens`, `pair_bytes` above `question_bytes`, a `score_check` that is not failed |
| `scores_have_the_form` | a finite score for each candidate, the engine and build of `Capabilities`, a usage |
| `the_right_text_is_above_the_wrong_one` | three very plain questions, each with a text that answers it and one on another subject |
| `a_shuffle_of_the_candidates_gives_the_same_scores` | four candidates in three orders: each keeps its score |
| `a_candidate_alone_scores_as_among_others` | each of the four alone |
| `an_empty_candidate_is_broken_in_its_score` | `broken` in its place, the others are scored and keep their order |
| `a_candidate_over_a_limit_is_bound_in_its_score` | over `pair_bytes`, and over `pair_tokens` where the driver counts: `bound` in its place |
| `a_question_over_a_limit_refuses_the_call` | over `question_bytes`, and over `pair_tokens` where the driver counts: the call is `bound` |
| `a_call_over_a_limit_is_bound` | one candidate over `candidates`, a byte over `call_bytes` |
| `a_wrong_request_is_schema` | no question, no candidates, no reach; a reach that the enum does not declare is `invalid_argument` `unknown_name` |
| `a_wider_reach_than_allowed_is_refused` | `reach`, and other regions for a hosted driver (skipped for a driver of the machine) |
| `a_call_over_the_places_is_busy` | every place at once, and one call more is `busy` (skipped over 8 places, or when the calls are too short) |
| `a_call_that_is_given_up_leaves_the_driver_working` | calls cancelled, more than the places |
| `a_refusal_holds_nothing_of_the_request` | a marker in the question and the candidates is in no refusal |
| `a_failed_score_check_denies_every_call` | only with `--failed-check`: `score_check` failed, and every call `denied` with an `Attempt`, also again and also with nothing to send |

`rerank-conformance` adds two checks of its own: a malformed request is not echoed, and a name that the contract does not declare is refused (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)). A driver behind a host that switched the rule off does not pass, neither these nor the case of the unknown reach.

What the server does (a failed request, loading, quota, a score that is no number, the wall time) cannot be ordered through the contract. The tests of the library `atoom.id/rerank` and a driver's own tests hold it.
