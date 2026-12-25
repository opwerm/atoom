# 0075. Pages that are pictures: the PDF driver draws them, the host has them read

Status: proposed, 2026-12-26. A design with a small trial: no code and no contract yet. The owner approved the build for after the release 0.31.0; the details here are proposals. It builds on [0068](0068-convert-is-a-port.md) and takes the step that [0071](0071-ai-is-a-port-for-each-task.md), section 4, left to its own record.

## Context

`convert/pdf` gives the text that a PDF holds. A scanned page holds a picture and no text. A file can be all such pages, or a few among pages with text. `convert/scan-openai` reads one JPEG or PNG. Between the two, a page must become a picture and a host must know which pages need that. Reading a page with a model takes seconds to a minute at home and costs money at a hosted service; a file can have hundreds of pages.

## Decision

1. **The host joins the two halves.** `convert/pdf` draws pages and reads nothing of them; a scan driver reads pictures and never sees a PDF. No driver calls another.
2. **The answer of `Convert` names the pages that may need reading.**
3. **A page is drawn, not taken apart**, in grey, as PNG, by an added call `Draw` in the same walled child that reads the text.
4. **The host keeps the text page by page**, each with the engine that made it.

The rules that every host would else write again (which text of a page wins, what is asked for again) are [below](#one-text-from-two-answers) and go to the port page with the build. A Go helper with no state may follow; it calls no driver for the host.

## Why the host

- The wall of 0068 stays: the parser of hostile files has no network, no credential and no queue.
- One page is one call that costs money, so one page is the unit of the queue, of the retries and of the money limit, and those are the host's already. A file of 900 pages that stops at page 500 goes on at page 501.
- The money limit is checked before each page, with `Price`, `Usage` and `Attempt` as they are.
- Which model wrote which page needs nothing new: each answer of the scan driver names its engine.
- **Reach.** The host gives the scan driver the same `allowed_reach` and `allowed_regions` as it has for the file: a picture of a page is the file's content. `convert/pdf` stays at `MACHINE`.

## Which pages

`Convert` adds two lists of page numbers, of the pages that were read:

| List | A page is in it when | What a host does by default |
| --- | --- | --- |
| `picture_pages` | pictures cover at least a quarter of the page and it has under 32 characters of text (white space not counted) | draws it and has it read |
| `picture_text_pages` | pictures cover at least three quarters of the page and it has 32 characters or more | keeps the text it has; may have it read again |

- A blank page and a page of lines alone are in neither. So is an empty page with a small logo.
- The second list holds the pages with a text layer over a scan, seen or unseen, and also pages with a background picture. The driver cannot tell a bad layer from a good one. A tiny layer, such as a page number or a stamp of the sender, leaves the page in the first list.
- What is covered is the union of the boxes of the image objects, those inside forms included. No image is decoded for it: in the trial the facts of a page cost 5 ms at most, and asking for an image's metadata cost 850 ms on a JPEG 2000 page.
- The lists hold at most 4,096 numbers together; `extent.marks_cut` says that more were left out. So they fit in the room the answer has beside its text.
- The quarter, the three quarters and the 32 are part of the driver's rules, and so of `build`. They are **not measured** on real files.

Text that is drawn as lines is in neither list. A host may ask `Draw` for any page.

## How a page is drawn

| | Draw the page (chosen) | Take the picture out as it is |
| --- | --- | --- |
| JBIG2, JPEG 2000, fax, Flate | PDFium decodes them | each needs a decoder outside the wall, or PDFium anyway |
| a page stored sideways | upright | sideways unless the driver turns it |
| two or more pictures on a page, strips | one picture | the host puts them together |
| text, stamps and notes over a picture | in the picture | lost |
| a JPEG that fills the page | decoded and encoded once more | the bytes as they are, smaller |

- **Grey**, one byte for each pixel, on white. go-pdfium fills a page with transparency black in colour mode and white in grey mode. Colour adds nothing to the reading of text.
- **The size is a longer side in pixels**, not a resolution: `max_side`, by default 2048 and at most 4096. The page is scaled so that its longer side has that length, whatever its size: about 175 dpi for A4. `convert/scan-openai` shrinks to 2048 by default, so more would be thrown away. A page of 5 m is so a small picture, not 1.6 billion pixels.
- **PNG.** It loses nothing before the model. JPEG at quality 85 was a quarter to a fifth of the size on grey noisy scans and larger on black-and-white ones; on one machine the size does not matter much.
- **Annotations are drawn**, and form fields, as a viewer shows them. A read page replaces the text of `Convert`, so what that text held of the form must be in the picture. No JavaScript runs.
- **A picture that PDFium cannot decode leaves a white page and no error.** In the trial a picture of 400 million pixels did not fit the memory of the child, and the page came out blank, with success. So the driver does not trust a success: a page during which the memory could not grow is `bound`, and a page drawn in one colour is not sent but listed in `empty_pages`. A real scan of a blank page has noise; a decode that fails for another reason looks like a blank page and is listed there too.

The limits of the child are those of 0068. Drawing one page took at most 196 MiB of data memory in the trial, below the default of 400 MiB.

## The contract

Additions to `atoom.convert.v1alpha1` alone:

```proto
service ConvertService {
  // ... Capabilities and Convert as they are
  rpc Draw(stream DrawRequest) returns (DrawResponse);
}

message CapabilitiesResponse {
  // ... 1 to 6 as they are
  Drawing drawing = 7;  // unset: the driver draws no pages
}

message Drawing {
  repeated string media_types = 1;  // of the pictures: image/png
  uint32 max_side = 2;             // the longest side a call may ask for
  uint32 pages = 3;                // the most pages one call may ask for
  uint64 bytes = 4;                // the most picture bytes of one answer
}

message DrawRequest {
  oneof content {
    DrawSource source = 1;  // first, once
    bytes chunk = 2;
  }
}

message DrawSource {
  Source source = 1;          // as for Convert
  repeated uint32 pages = 2;  // from 1, rising, at least one
  uint32 max_side = 3;        // 0: the driver's default
}

message DrawResponse {
  repeated PagePicture pictures = 1;  // of the first pages asked, in order
  repeated uint32 empty_pages = 2;    // drawn in one colour: nothing is sent to be read
  repeated uint32 failed_pages = 3;   // PDFium cannot load them
  Engine engine = 4;
  string build = 5;
}

message PagePicture {
  uint32 page = 1;
  string media_type = 2;
  bytes data = 3;
  uint32 width = 4;
  uint32 height = 5;
}

message ConvertResponse {
  // ... 1 to 5 as they are
  repeated uint32 picture_pages = 6;
  repeated uint32 picture_text_pages = 7;
}

message Extent {
  // ... as it is
  bool marks_cut = 8;
}
```

- **One call draws several pages**, by default at most 16 and at most 12 MiB of pictures. The child draws them in order; when the time, the memory or the bytes run out, the answer holds what is done, and the host asks for the rest. Only when the first page asked cannot be done is the call refused (`bound`, `slow`, `killed`): the refusal is then about that page, and the host goes on with the next.
- A page beyond the file, a number twice or more pages than allowed is `schema`.
- A host with pictures this large raises its client's read limit, as for a long text.
- A host asks `Draw` only of a driver whose `Capabilities` has `drawing`.

### What the conformance kit checks

With files the kit makes, for a driver that says `drawing`:

| Group | Cases |
| --- | --- |
| marks | a picture page, a text page, a blank page, a page of lines, a page with a small logo, a picture with an unseen text layer, a picture with a page number: the two lists are exactly as above |
| draw | each page asked comes once, in order; a PNG that decodes, its longer side `max_side`; a mark in one corner of the page is in that corner, also with `/Rotate`; a stamp and text over a picture are in it; a transparent page is white behind; a blank page is in `empty_pages` |
| bounds | a very large page is scaled, not refused; a picture too large to decode is `bound`, never a white picture; a partial answer gives the first pages, and the rest can be asked again |
| request | page 0, a page beyond the file, a page twice, too many pages, a side over the limit: `schema` |
| as `Convert` | never cases, hygiene, cancelled and stalled calls, many calls at once |

## One text from two answers

A host keeps one row for each page: its mark, its text, `engine`, `build`, `usage`, `text_cut` and the tries.

| | Rule |
| --- | --- |
| place | by the page number the host asked `Draw` for; a scan driver always says page 1 |
| a page read by a scan driver, with text | that text replaces what `Convert` gave for the page |
| read, no text | the text of `Convert` stays |
| `text_cut` | of each page; the file's is set when any page's is |
| `input_cut` | from `Convert` alone: pages beyond its limit have no mark. A host that wants them read raises `--pages` |
| a page that failed | keeps the text of `Convert`; the file says that it is not complete |
| a new `build` of the scan driver | the marked pages are drawn and read again, if the host wants to pay; nothing else |
| a new `build` of the PDF driver | `Convert` again. A page already read, still in `picture_pages`, keeps its text: a new drawing alone is no reason to pay again |

The build that adds the lists is a new `build`, so a host converts its files again and gets them.

## Trial

Made-up PDFs, drawn with the PDFium of the driver (`chromium/8111` in wazero), one process for each file, one thread, with the walls of the child (limits, Landlock, seccomp). One A4 page of small text on noisy grey paper. An x86-64 desktop under heavy other load, so the times are too high; median of 3. Memory is from a run without Landlock, which hides it.

| Picture in the file (300 dpi unless said) | Time to draw at 150 / 200 / 300 dpi | PNG KiB | JPEG KiB (85) | Peak resident / data memory, MiB, at 300 |
| --- | --- | --- | --- | --- |
| JPEG, grey | 0.34 / 0.43 / 0.57 s | 973 / 1728 / 3490 | 192 / 361 / 883 | 123 / 167 |
| JPEG, colour | 0.43 / 0.48 / 0.59 s | 972 / 1727 / 3487 | 191 / 360 / 882 | 155 / 196 |
| JPEG, 172 dpi | 0.17 / 0.23 / 0.26 s | 963 / 1491 / 2590 | 240 / 407 / 772 | 99 / 147 |
| Flate, grey | 0.31 / 0.41 / 0.57 s | 967 / 1818 / 4153 | 184 / 346 / 851 | 129 / 176 |
| CCITT group 4 | 0.16 / 0.30 / 0.24 s | 92 / 127 / 209 | 143 / 217 / 388 | 72 / 113 |
| JBIG2 (generic region, MMR) | 0.21 / 0.32 / 0.24 s | 92 / 127 / 209 | 143 / 217 / 388 | 72 / 117 |
| JPEG 2000 | 1.03 / 0.92 / 1.71 s | 956 / 1686 / 3482 | 224 / 395 / 814 | 134 / 181 |
| JPEG, page with `/Rotate 90` | 0.41 / 0.63 / 1.02 s | 971 / 1730 / 3489 | 192 / 360 / 881 | 118 / 163 |
| two JPEG pictures | 0.49 / 0.66 / 0.56 s | 972 / 1728 / 3491 | 193 / 361 / 875 | 103 / 146 |
| JPEG with text and a stamp over it | 0.37 / 0.42 / 0.60 s | 982 / 1737 / 3490 | 208 / 384 / 917 | 123 / 167 |

Starting PDFium in a child took 0.1 to 0.4 s more, once for each call; encoding PNG took up to 0.7 s at 300 dpi. All pictures came out upright, with what lay over them.

**Read back** by `convert/scan-openai` with a 0.8 B model on the processor of the same machine, 135 words in Dutch and Russian:

| Drawn page | Words right | Time for the page |
| --- | --- | --- |
| JPEG 300 dpi, drawn at 60 / 75 / 100 dpi | 134 / 134 / 134 | 18 to 24 s |
| the same, drawn at 150 / 200 / 300 dpi | 135 / 133 / 133 | 28 to 34 s |
| JPEG 172 dpi, drawn at 150 / 200 dpi | 135 / 135 | 37 to 41 s |
| JBIG2, drawn at 150 / 200 dpi | 135 / 135 | 34 to 35 s |

The misses were a Latin letter in a Russian word and one word changed to a near one. A clean printed page is too easy to choose a resolution by: it says that drawing loses nothing that matters, not where real scans stop being readable.

**Not tried:** JBIG2 with arithmetic coding or symbols (no encoder at hand; it is slower to decode), pictures inside forms, form fields in a drawing, many strips on a page, real scans, arm64, many pages in one call.

## Roads not taken

| Way | Why not |
| --- | --- |
| a driver that calls the PDF driver and a scan driver | it holds the file and a network, keeps no queue between calls, and a long file starts again at page 1 or the driver grows a state |
| the PDF driver asks a scan driver | the parser of hostile files gets a way out of its wall |
| drawing inside the scan driver | a second parser of hostile files, next to a credential ([0071](0071-ai-is-a-port-for-each-task.md)) |
| a block in the host's process that runs the whole loop | the queue, the store and the money limit are each host's own; a helper for the joining rules alone stays possible |
| a hosted reader takes the PDF | hosted only, and more than one page needs object storage |
| one page in one call | the file is sent and opened once for each page |
| all pages in one stream of answers | 0068 keeps answers whole; a cut stream and a long call are harder for every host than a list of pages to ask again |
| the picture taken out as it is | table above |
| a list of every page with its facts | large for long files, and each host would write the rule again |

## Open

| Question | Proposed |
| --- | --- |
| Are pages of `picture_text_pages` read again? | no; a host may offer it for one file |
| How long a side? | 2048; to be measured on real scans with the model that will read them |
| Is a quarter of the page the right bound? | yes, until real files say else |
