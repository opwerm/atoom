# The cases of ask/conformance

In the order they run. Each name is what a driver must do.

- `capabilities_say_what_the_caller_may_use`
- `three_numbers_and_that_was_not_me`
- `a_question_is_opened_and_answered`
- `a_locale_is_used_and_never_refused`
- `only_a_listed_person_answers`
- `a_press_of_no_offered_choice_or_of_another_message_changes_nothing`
- `a_question_is_answered_once`
- `a_number_can_be_the_label`
- `a_wrong_request_is_refused`
- `an_unknown_or_foreign_template_or_destination_is_refused`
- `a_repeat_of_a_key_asks_nothing`
- `a_cancelled_question_takes_no_answer`
- `an_expired_question_takes_no_answer`
- `get_waits_for_the_answer`
- `an_unknown_question_is_absent`
- `a_question_with_no_reply_is_unknown_and_opens_nothing`
- `a_provider_refusal_has_its_reason_and_is_not_remembered`
- `a_quota_of_the_provider_says_how_long_to_wait`
- `a_limit_of_a_destination_says_how_long_to_wait`
- `too_many_open_questions_is_busy`

`ask-conformance` also sends names that the contract does not declare (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)): a driver behind a host that switched the rule off does not pass.
