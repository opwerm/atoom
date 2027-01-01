# The cases of the search suite

Every answer in a case is also held to the kit's model. The rules the cases hold a driver to are on the [port's page](../../docs/search-port.md).

| Case | What it holds |
| --- | --- |
| `capabilities_name_the_engine_and_the_build` | an engine, a build, and the languages of the kit's declaration |
| `a_cursor_begins_at_0_and_moves_by_1` | revision 0 for a scope nobody wrote; the state comes back as written, empty and 64 KiB included; a scope of its own for each |
| `another_revision_is_refused_and_writes_nothing` | `aborted`/`version` for a revision before, after and far beyond; no document and no cursor moved |
| `of_many_writers_at_one_revision_one_wins` | eight writers, five rounds: one wins each, and only what it wrote is there |
| `a_put_replaces_the_whole_document` | texts, fields, elements, tenant and time of the document before are gone |
| `a_set_replaces_fields_and_leaves_the_texts` | fields and whole groups; an empty value clears; absent ids are named once |
| `the_changes_of_a_request_keep_their_order` | put, set, remove and put of one document in one request, over a document that was there and one that was not |
| `one_bad_change_refuses_the_whole_request` | every rule on a change, with its path; the largest document that is allowed |
| `a_reader_sees_a_whole_apply_or_none_of_it` | counts read while a writer replaces 40 documents at a time, also while `Erase` runs |
| `a_query_names_its_scopes_and_tenants` | no scope or no tenant is refused; `*` stands alone; names are no patterns |
| `nothing_of_another_tenant_or_scope_is_told` | 1,200 combinations of grants, texts and filters: no hit, count, facet value or further page tells of another tenant; a page token does not carry its grant; a write stays in its scope |
| `words_are_folded` | case, accents, `ß`, `ł`, final sigma, `ё` and `й`, compatibility forms, signs inside a word, a word of 3,000 bytes |
| `a_phrase_is_as_written_and_in_order` | no other forms and no other order; no phrase over two parts; quotes that do not close |
| `the_beginning_of_a_word` | `договор*`; fewer than three letters are refused; nothing in the middle; no meaning inside a phrase or a word |
| `or_joins_two_things` | two neighbours; `OR` in capitals; `OR` at the start, at the end and beside `-word`; a word of several parts after it is a phrase |
| `words_of_two_texts_do_not_meet` | words of two texts do not meet; the first place and the number of places |
| `words_meet_across_the_names_and_one_text` | names with a text and names alone; a phrase inside one name joins, a phrase out of a name does not; `-word`, `OR`, beginnings; a name has no other forms |
| `the_place_and_the_count_of_a_hit` | the first place with a word of the query itself; the names count as one place |
| `words_of_a_long_text_meet_across_its_cuts` | words and phrases of two pieces of one text; no phrase over a cut |
| `a_budget_marks_a_document_partly_searchable` | at the edge of `beside_names` and `beside_text`; the mark in `Apply` and in hits; it goes with the text and stays over a `set` |
| `a_document_and_a_request_are_bounded` | a document over what is kept beside its places is written and marked; two such in one request are refused and nothing of them stays; one alone is written |
| `the_base_forms_count_against_a_request` | a request under the bound by its words as written and over it with their base forms is refused, and nothing of it stays |
| `many_names_stay_whole` | names that take several places: each stays whole, and names alone find the document |
| `a_phrase_beside_a_document_of_many_places` | a phrase of names beside a word that 16,000 places of one document hold is answered in a time that does not grow with the square of the places |
| `a_minus_hides_the_whole_document` | a word in another part, over the cut, in another form; phrases, beginnings, and words of several parts |
| `a_query_with_nothing_to_look_for` | a blank text asks the filters only; signs only or `-word` only is refused; 64 words are the most |
| `signs_in_a_query_mean_nothing_to_the_database` | more than 40 texts with FTS5, tsquery and SQL signs, alone, hidden and in quotes; the same as ids, tenants, scopes and values |
| `a_long_part_is_cut` | at 4,000 words, 255 repeats of a word and 500,000 bytes, each at its edge; 65,536 places at most |
| `a_word_that_is_there_a_thousand_times` | 1,201 times in one part: phrases near its end, no phrase that is not there, counts of documents |
| `word_forms_and_languages` | a hint, no hint and a hint of another language; the languages of a query; pairs of forms both ways |
| `an_exact_part_is_found_as_written` | names and addresses: no other form finds or hides them, a beginning and a phrase do; marks in such a part |
| `a_document_with_no_part_is_found_by_its_fields` | documents with fields and no part: a query with no text finds them newest first, under filters, ranges, `none` and a time, with facets; a `set` and a removal of one |
| `filters_on_fields` | one value and many, ranges, time, `none`, documents without the field |
| `filters_on_groups` | all conditions hold for one element; `none` of a group |
| `the_largest_filters_beside_any_grant` | one filter of 2,000 values, as it is and turned round with `none`; 25,600 values in 16 filters, and in 16 conditions of 16 filters on a group; each beside 1 to 100 scopes and tenants, with and without words; one value more in a filter, or in all of them together, is refused |
| `what_is_not_declared_is_refused` | fields, members, types and sizes of filters and facets, with their paths |
| `facets_count_documents` | documents, not values or elements; order, ties and limits; the count under a filter and a text |
| `pages_hold_every_document_once` | many documents of one time and one id in two scopes, on pages of 1 to 200 |
| `a_page_token_is_for_its_query` | refused with another query, and cut or longer; another page size is the same query |
| `marks_are_in_the_text_as_sent` | byte offsets in the text as sent; each word of a phrase, once; `-word` marks nothing |
| `the_best_match_comes_first` | the rarer word, the shorter text and more places first; equal ones newest first; other tenants and scopes change no order; a token for its order; no words is newest first |
| `the_best_match_ranks_the_newest_that_match` | one document more than are ranked: `ranking_cut`, and the oldest is not in the order |
| `erase_changes_no_answer` | `Erase` serves or is `unimplemented`, as `Capabilities` says; the answers are the same after it |
| `the_same_answers_as_the_model` | 1,500 documents with changes and 600 random queries, newest and best match first, their facets and marks |

`conformance.RunEveryLanguage` is one more check, for a driver started under another declaration (`conformance.EveryLanguage()`, 23 languages): the largest query, grant and filters, the cut by bytes and the fullest rows, with the largest budgets beside them, where they weigh most. A driver's tests call it.

What the suite cannot see through the contract, each driver tests on its own: that `Erase` leaves no word in the files, that a restart keeps what was answered, and that a build of another declaration is refused.

`search-conformance` also sends names that the contract does not declare (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)), and an order that is not one is `invalid_argument` `unknown_name`: a driver behind a host that switched the rule off does not pass.
