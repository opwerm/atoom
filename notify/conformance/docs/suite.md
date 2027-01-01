# The cases of notify/conformance

In the order they run. Each name is what a driver must do.

- `capabilities_say_what_the_caller_may_use`
- `a_send_is_accepted_and_delivered`
- `a_locale_is_used_and_never_refused`
- `a_repeat_of_a_key_answers_the_first_and_sends_nothing`
- `the_same_key_with_another_request_is_a_conflict`
- `a_key_or_a_name_of_a_wrong_form_is_refused`
- `a_missing_or_extra_field_is_refused`
- `a_value_of_a_wrong_type_or_range_is_refused`
- `a_value_outside_its_pattern_or_words_is_refused`
- `every_form_of_a_link_is_refused`
- `every_form_of_a_secret_is_refused`
- `an_ip_address_a_version_and_plain_words_are_not_links`
- `an_unknown_or_foreign_template_is_refused`
- `an_unknown_or_foreign_destination_is_refused`
- `a_named_destination_takes_no_recipient`
- `a_class_takes_one_recipient_inside_its_rule`
- `a_class_takes_only_its_templates`
- `a_counted_template_is_not_delivered`
- `a_limit_says_how_long_to_wait`
- `a_provider_refusal_has_its_reason_and_is_not_remembered`
- `a_quota_of_the_provider_says_how_long_to_wait`
- `a_message_with_no_reply_is_unknown_and_never_sent_twice`
- `a_caller_that_is_gone_is_told_nothing_of_the_message`

`notify-conformance` also sends names that the contract does not declare (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)): a driver behind a host that switched the rule off does not pass.
