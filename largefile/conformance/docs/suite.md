# The cases of the large file suite

The rules the cases hold a driver to are on the [port's page](../../docs/largefile-port.md).

| Case | What it holds |
| --- | --- |
| `capabilities_name_the_largest_file` | the largest file is over a few messages |
| `a_file_larger_than_a_message_goes_in_and_comes_out` | 12 MiB and some bytes; `Stat` says its size and time, and a hash only if it is the file's |
| `an_empty_file_is_a_file` | written, read and listed |
| `a_name_is_never_replaced` | the same bytes, others and none are `taken`, and the file stays |
| `of_many_writers_of_one_name_exactly_one_wins` | 8 writers at once, three times; the winner's bytes are there |
| `a_body_that_is_short_long_or_another_leaves_nothing` | `digest`; nothing is read, stated or listed; the name stays free |
| `a_stream_that_breaks_leaves_nothing` | the source fails at the start, in the middle, before and after the last byte; the caller's context ends |
| `a_stream_out_of_order_is_refused` | no message, a chunk first, two headers, a short hash: `schema` |
| `a_file_over_the_largest_is_refused_before_its_bytes` | `bound` from the header alone |
| `a_range_is_read` | the start, across chunks, the end, past the end, at the end (no bytes); an offset past it is `out_of_range` / `bound` |
| `a_file_that_is_not_there_is_absent` | also a directory's name and a name below a file |
| `a_path_that_is_not_one_is_refused` | `path`, for every call |
| `a_listing_is_in_byte_order_over_pages_with_sizes` | `a-b` before `a/b`; page sizes of 1, 3, 8 and the default; prefixes that end in the middle of a segment |
| `a_refusal_holds_no_value` | no refusal holds a path or the content |

The cases of uploads in pieces. A driver without them (0 pieces in `Capabilities`) is held by the first to `unimplemented`, and the others have nothing to hold it to:

| Case | What it holds |
| --- | --- |
| `the_bounds_of_a_piece_agree` | the bounds of `Capabilities` agree; without pieces they are all 0 and `Begin` is `unimplemented` |
| `a_file_goes_in_in_pieces_and_comes_out` | three pieces; the same file again is `taken` and the file stays |
| `an_unfinished_upload_is_not_seen` | with every piece and no `Commit` nothing is read, stated or listed |
| `a_resumed_upload_holds_what_it_said` | `Begin` with the token answers the held pieces; a token of another file starts a new upload |
| `a_piece_sent_again_is_taken` | |
| `a_piece_that_is_wrong_is_not_held` | other bytes, short, long, the wrong size for its place: `digest` |
| `a_commit_with_another_list_is_refused` | a piece missing, too few, too many, another order: `digest`, and the right list commits after it |
| `a_token_that_names_no_upload_is_absent` | `Part` and `Commit` are `absent`, `Abort` succeeds, `Begin` starts anew |
| `a_token_of_one_path_names_no_upload_of_another` | under another path `Part` and `Commit` are `absent`, `Abort` removes nothing of the upload, `Begin` starts anew |
| `an_abort_ends_an_upload_and_removes_no_file` | also an `Abort` after a `Commit` |
| `of_many_commits_of_one_name_exactly_one_wins` | 4 uploads and one `Create` of one name: one wins; a loser is `taken`, or `absent` and then `taken` when asked again |
| `an_upload_request_that_is_wrong_is_refused` | `path`, `schema`, `bound` |

The cases of deleting:

| Case | Runs | What it holds |
| --- | --- | --- |
| `without_the_delete_service_every_delete_is_refused` | when the driver was not asked for it | `unimplemented`, for a file and for no file; the file stays |
| `a_delete_removes_the_file_and_no_other` | with it | the file is not read, stated or listed; longer names stay; absent is success, also the same delete again, a directory's name and a name below a file; a new `Create` of the name is taken |
| `a_delete_of_a_path_that_is_not_one_is_refused` | with it | `path` |
| `deletes_of_one_file_at_once_all_succeed` | with it | 8 at once, three times |
| `a_refused_delete_holds_no_value` | with it | no refusal holds the path |
| `a_locked_file_is_locked_and_stays` | with it, and a lock | `locked`, twice; the file is read; the refusal holds no value |

`largefile-conformance` adds two checks of its own: a malformed request is not echoed, and a name that the contract does not declare is refused (`codec.CheckUnknownName`, [record 0104](../../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)): a driver behind a host that switched the rule off does not pass.

What cannot be ordered through the contract (a process that is killed in a write, the memory, the times, what a backend answers) is held by a driver's own tests.
