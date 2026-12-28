# 0087. An answer that only repeats itself is ended early

Status: accepted, 2026-12-28 (the owner decided to build it now). It adds to [0071](0071-ai-is-a-port-for-each-task.md), and uses `text_unread` of [0068](0068-convert-is-a-port.md) for one more case.

## Context

A small model that writes down a page may get stuck. After good text it writes one line, one row or one sign again and again, until its token limit ends it. Two things are wrong with that.

- **It costs the most time of all pages.** A limit that fits a full page is thousands of tokens, and the loop uses them all.
- **The mark is wrong.** The answer says `text_cut`: text was cut at a limit. The port tells a host to read such a file again after a limit goes up, and a loop would only loop for longer.

## Decision

1. **The client looks at the text while it is written, and hangs up when the end only repeats itself.** So the question asks for the answer in pieces (`stream`). llama.cpp stops its work when the caller goes away.
2. **What a loop is:** the end of the text repeats one unit of at most 400 characters, 12 times after the first and over at least 800 characters. A unit with no letter and no digit must be there 40 times more: a form may hold many empty rows that are all alike.
3. **The good start is kept**, with the first of the repeats when that holds a letter or a digit. It may be empty.
4. **`convert/scan-openai` says `text_unread`, and not `text_cut`:** the field stands for a part whose reading the driver gave up. The contract does not change.
5. **A loop that reached the token limit first is treated the same way**, also when the server answered in one piece.
6. **It is the driver's wish for each question** (`model.Task.EndLoops`), and it is for free text. With a schema a cut answer is refused, so there is no start to keep.
7. **`--keep-loops` switches it off**, for a server that cannot answer in pieces. The driver then has the `build` of before.

## Consequences

- The `build` of `convert/scan-openai` changes. A host may read its pages again, and need not: only pages that were `text_cut` can come out better.
- A host that looks for `text_cut` to find a page with a missing part must look for `text_unread` too.
- **After a hang-up the tokens are not known,** because a server counts them in its last event. `usage` is then unset, which means not known, and there is no cost. For a hosted service with a money limit that matters: `--keep-loops` gives the count back.
- A page that really holds the same row more than 13 times over 800 characters loses what follows. It is marked, so a host can have it read in another way.
- A model that goes round in other words each time is not found. It still runs to its limit and says `text_cut`.
- A loop inside the thinking of a model is not looked at.

## How it was tried

On several hundred answers of a page model of 0.8 B parameters to a public set of page pictures. Of the answers that ran to their limit, most ended early, and none before the end of its good text. No answer that had ended by itself was taken for a loop. A smaller threshold (8 times, 200 characters) cut good text on a page of a newspaper. The hang-up was tried with llama.cpp build 13709: the server was free again within a tenth of a second.

## Roads not taken

| Way | Why not |
| --- | --- |
| a penalty for repeats in the server's sampling | it changes good answers too: tables and lists repeat themselves |
| a lower token limit | it cuts full pages |
| take the loop off afterwards, in the host | the time is spent by then; it stays useful for loops that are not exact |
| a new field for a loop | `text_unread` says what a host needs: text is missing, and a higher limit does not help |
| for descriptions of pictures too | half a description is none ([0071](0071-ai-is-a-port-for-each-task.md)), so it would only save time; it can follow |
