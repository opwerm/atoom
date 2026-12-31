# 0075. Pages that are pictures: the PDF driver draws them, the host has them read

Status: accepted (to be confirmed by the owner); proposed 2026-12-26. A design with small trials; the contract, the gate, the kit and `convert/pdf` are built, and released from v0.32.0. The owner approved the build for after the release 0.31.0. Still open: the thresholds (a quarter, three quarters, 32) are not measured, the resolution is to be tried on real scans, and JPEG is a later field. It builds on [0068](0068-convert-is-a-port.md) and takes the step that [0071](0071-ai-is-a-port-for-each-task.md), section 4, left to its own record.

## Context

`convert/pdf` gives the text that a PDF holds. A scanned page holds a picture and no text; a file can be all such pages, or a few among pages with text. `convert/scan-openai` reads one JPEG or PNG. Reading a page with a model takes seconds to a minute at home and costs money at a hosted service.

## Decision

1. **The host joins the two halves.** `convert/pdf` draws pages and reads nothing of them; a scan driver reads pictures and never sees a PDF. No driver calls another.
2. **The answer of `Convert` names the pages that may need reading**, and a long file can be converted in parts.
3. **A page is drawn, not taken apart**, in grey, as PNG, by an added call `Draw` in the same walled child that reads the text.
4. **A read text is added to the text of `Convert`, never put in its place.** Each is kept with the engine that made it.

## Why the host

- The wall of 0068 stays: the parser of hostile files has no network, no credential and no queue.
- One page is one call that costs money, so the page is the unit of the queue, the retries and the money limit, which are the host's already. A reading that stops at page 500 goes on at page 501.
- Which model wrote which page needs nothing new: each answer of the scan driver names its engine.
- **Reach.** The host gives the scan driver the `allowed_reach` and `allowed_regions` it has for the file: a picture of a page is the file's content. `convert/pdf` stays at `MACHINE`. Which reader is asked first, one at home or a hosted one, is the host's choice.

## Which pages

`Convert` adds two lists of page numbers, of the pages it read:

| List | A page is in it when | What a host does by default |
| --- | --- | --- |
| `picture_pages` | pictures cover at least a quarter of the page and it has under 32 characters of text (white space not counted) | draws it and has it read |
| `picture_text_pages` | pictures cover at least three quarters of the page and it has 32 characters or more | does not read it again |

- A blank page, a page of lines alone and an empty page with a small logo are in neither.
- The second list holds the pages with a text layer over a scan, and pages with a background picture. The driver cannot tell a bad layer from a good one.
- What is covered is the union of the boxes of the image objects, those inside forms included. No image is decoded for it: the facts of a page cost 5 ms at most, and asking for an image's metadata cost 850 ms on a JPEG 2000 page.
- The lists hold at most 8,192 numbers together, so they fit beside the text; `extent.marks_cut` says that more were left out.
- The quarter, the three quarters and the 32 are rules of the driver, part of `build`, and **not measured** on real files. Text drawn as lines is in neither list; a host may ask `Draw` for any page.
- **No picture shows a password.** A widget that the text does not give, as the value of a password field or one that cannot be told from it, is taken out of the page in memory before it is drawn; where the widgets of a page cannot all be judged, the page is failed. The PNG is checked chunk by chunk in the parent, which does not decode its pixels: they are made from a hostile file, and a host decodes them with care.
- **As built:** the child marks after it has sent the text and the notes, in a pass of its own, so a death there costs marks and no text (`marks_cut`). It has half of the time the annotations left. Coverage is counted on a grid of 100 by 100 over the page's crop box. The library keeps a handle of every object it is asked for, so at most 20,000 objects of a page, 250,000 of a file and forms 16 deep are looked at, the pages with little text first; a page that could not be judged sets `marks_cut`. After the marks the child looks at the drawings of fields with no value ([the driver's page](../../convert/pdf/README.md#a-text-that-only-a-fields-drawing-holds)), with a share of the time of its own; it has said by then that the marks are whole, so a death there keeps them and says `text_unread`. The same walk asks for the bitmaps of a one-colour drawing, and a page with more objects than are looked at is `failed_pages` with `picture`, not blank.

## How a page is drawn

The whole page is drawn. Taking the picture out as it is would need a decoder for JBIG2, JPEG 2000 and fax outside the wall, would leave a sideways page sideways and several pictures apart, and would lose what lies over them.

- **Grey** on white. go-pdfium fills a page with transparency black in colour mode and white in grey mode.
- **The size is a longer side in pixels**: `max_side`, by default 2048, at most 4096, about 175 dpi for A4. A page of 5 m is so a small picture, not a failure.
- **Annotations and form fields are drawn**, as a viewer shows them, with no JavaScript: what only a drawing holds, such as a stamp, is not in the text of `Convert`, and this is the way to get it.
- **Resolution is to be tested on real scans together with the image token limit of the model server**, which may shrink more than `max_side` does: in the trial 150, 200 and 300 dpi gave the same number of input tokens.

### Blank, or not decoded

PDFium draws a picture it cannot decode as nothing, and reports success. So for a page that comes out **in one colour and has pictures**, the driver asks PDFium for the bitmap of each image object (4 to 70 ms in the trial, 240 ms for 100 million pixels):

| Trial case | Drawn page | Bitmap of the picture | Answer |
| --- | --- | --- | --- |
| really white: JPEG, JPEG 2000, Flate, JBIG2 | white | one colour | `blank_pages` |
| junk or a bare start of JPEG or JPEG 2000; half a JPEG 2000; junk JBIG2 | white, success | error | `failed_pages` |
| 400 million pixels | white, success | error, and the memory could not grow | `bound` |
| half a JPEG, Flate, CCITT or JBIG2; a spoiled stretch in one | partly drawn or noise | no error | a picture, sent |
| junk Flate; junk CCITT | black; noise | no error | `blank_pages`; a picture |

**The driver cannot know that a picture is whole.** A damaged stream can decode to part of a page, to noise or to one colour with no error, and a picture that failed beside something else drawn is not asked about. So a page of `picture_pages` that comes back blank, or is read with no text, is **"not read, check"**, not "done".

A page during which the memory could not grow is `bound`, and the child draws no further: the answer ends before it.

## Long files

The child of the driver, all 5,000 pages of made-up files, `--text-bytes` 16 MiB, on a loaded machine:

| File | `memory_bytes` | Result |
| --- | --- | --- |
| 5,000 pages of 3 KB text | 400 MiB | all read, 17 s, 75 MiB peak |
| 5,000 scanned pages, 231 MiB | 400 MiB | `bound`: the file must fit in the module |
| the same | 1 GiB | 1 s, 756 MiB peak |

Time and memory are settings (`--input-bytes`, `--pages`, `--wall`, `--cpu`, `--memory-bytes`). Text is not: 16 MiB is the port's most, a dense book of 5,000 pages in a script of two bytes a letter has about twice that, and one call that must end in time reads all or nothing. So `Source` gets **`first_page`**: `Convert` reads at most `--pages` pages from there, and `input_cut` says that the file goes on after the last one read. The next part starts after it, or, when `text_cut`, at it. A driver that knows the field sets `extent.first_page` in **every** answer, the page it read from, 1 when the host sent 0. A driver that does not know it starts at page 1 and leaves it 0. A host that sent a page above 1 takes the answer only when the echo is that page, else it would take the pages from 1 for those it asked for; `convert.Send` enforces this (`ErrFirstPage`), and the kit holds every driver to it: an echo and the pages from there, or 0 and the pages from 1. A driver with `drawing` must know the field. A driver without `drawing` answers `Draw` with `unimplemented`.

## The contract

Additions to `atoom.convert.v1alpha1` alone:

```proto
service ConvertService {
  rpc Draw(stream DrawRequest) returns (DrawResponse);
}
message Source { uint32 first_page = 6; }  // 0 and 1: from the start; beyond the file or set for Draw: schema
message Extent { bool marks_cut = 8; uint32 first_page = 9; }
message ConvertResponse {
  repeated uint32 picture_pages = 6;
  repeated uint32 picture_text_pages = 7;
}
message CapabilitiesResponse { Drawing drawing = 7; }  // unset: the driver draws no pages
message Drawing {
  repeated string media_types = 1;  // image/png
  uint32 max_side = 2;
  uint32 pages = 3;                 // the most pages of one call
  uint64 bytes = 4;                 // the most picture bytes of one answer
  uint64 wall_ms = 5;
}
message DrawRequest {
  oneof content {
    DrawSource source = 1;  // first, once
    bytes chunk = 2;
  }
}
message DrawSource {
  Source source = 1;
  repeated uint32 pages = 2;  // from 1, rising, at least one
  uint32 max_side = 3;        // 0: the driver's default
}
message DrawResponse {
  repeated PagePicture pictures = 1;
  repeated uint32 blank_pages = 2;       // one colour, and PDFium decoded what the page holds; see above
  repeated FailedPage failed_pages = 3;
  Engine engine = 4;
  string build = 5;
}
message PagePicture { uint32 page = 1; string media_type = 2; bytes data = 3; uint32 width = 4; uint32 height = 5; }
message FailedPage {
  uint32 page = 1;
  string reason = 2;  // "page": PDFium cannot load it; "picture": it cannot decode a picture of it
}
```

- **One call draws several pages.** The child draws them in order; when the time, the memory or the bytes run out, the answer holds what is done, and the host asks for the rest. Only when the first page asked cannot be done is the call refused (`bound`, `slow`, `killed`): that is about this page.
- A page beyond the file, a number twice or more pages than allowed is `schema`.

### How much one answer holds

Each call sends the whole file again, so the limits of an answer are **settings of the driver**, shown in `Capabilities`:

| Flag | Default | Most |
| --- | --- | --- |
| `--draw-pages` | 32 | 256 |
| `--draw-bytes` (least 17 MiB, one picture of any kind) | 32 MiB | 128 MiB |
| `--draw-wall`, and CPU time with it | 2 min | as `--wall` |
| `--max-side` | 4096 | 4096 |

A file of 400 MiB with 1,000 grey noisy scans, at 2048 a PNG of 1.3 MiB each:

| Limits of an answer | Pages in one | Sendings | Bytes sent |
| --- | --- | --- | --- |
| 32 pages, 12 MiB | 9 | 112 | 44 GiB |
| the defaults | 24 | 42 | 16 GiB |
| 128 pages, 128 MiB, and a longer wall | 98 | 11 | 4 GiB |

- **Message size.** gRPC clients take 4 MiB by default, as does the Rust client of `connectrpc`: a host raises its read limit to `bytes` and a margin.
- **Memory.** The driver holds the pictures and the encoded answer: the container needs *files at once* × (`memory_bytes` + `input_bytes` + 3 × `draw-bytes`) and 128 MiB; measured with the built driver, pictures cost it about 2 × `draw-bytes` (`convert/pdf/README.md`, Measured).
- **PNG, not JPEG.** At 2048 a noisy grey page is 1,331 KiB as PNG and 270 to 378 KiB as JPEG (quality 85 to 90); a black-and-white page is 112 against 183 to 209. With the defaults JPEG would save 10 of the 42 sendings; the two limits save more, lose nothing before the model, and need no second format. JPEG can be added later as a field of `DrawSource`.

### What the conformance kit checks

With files the kit makes: the two lists exactly; each page asked once, in order, a PNG whose longer side is `max_side`; upright with `/Rotate`; stamps and text over a picture; white behind transparency; white pictures in `blank_pages`; junk in `failed_pages`; a very large page scaled; a picture too large to decode `bound`; a partial answer and the rest asked again; `first_page` (for every driver: the echo rule above); a `Draw` cancelled while the engine draws; the `schema` cases; the never, hygiene and call cases of `Convert`.

## One page, two texts

A host keeps for each page: its mark, the text of `Convert`, the read text, each with `engine`, `build` and `text_cut`, the usage and the tries.

- **Both texts are kept, `Convert`'s first, then the read one.** A page of `picture_pages` can hold a few characters of exact text (a number, a date, a stamp), and a small model can get much of a real scan wrong. A host that wants one clean text may choose.
- The place is the page number the host asked `Draw` for; a scan driver always says page 1.
- A page not drawn or not read says so beside the text of `Convert`.
- A new `build` of the scan driver: the marked pages may be read again. A new `build` of the PDF driver: `Convert` again; a page already read is not read again for that alone.

## Trial

Made-up A4 pages, drawn with the PDFium of the driver (`chromium/8111` in wazero), one process for each file, one thread, inside the child's limits, Landlock and seccomp, on a machine under heavy other load. JPEG (grey, colour, 172 dpi), Flate, CCITT, JBIG2 (MMR), JPEG 2000, `/Rotate 90`, two pictures, text and a stamp over a picture: all came out upright and whole.

| At 150 to 300 dpi | |
| --- | --- |
| time to draw, median of 3 | 0.16 to 1.0 s; JPEG 2000 up to 1.7 s |
| starting PDFium in a child; encoding PNG | 0.1 to 0.4 s; up to 0.7 s |
| data memory of the child, most | 196 MiB |

**Read back** by `convert/scan-openai` with a 0.8 B model on the processor, 135 words in Dutch and Russian, drawn at 60 to 300 dpi: 133 to 135 right, 18 to 41 s a page. A clean printed page is too easy to choose a resolution by.

**Not tried:** JBIG2 with arithmetic coding or symbols, form fields in a drawing, many strips on a page, real scans, arm64. Pictures inside forms, many pages in one call and a file of 400 MiB were tried with the built driver (`convert/pdf/README.md`, Measured).

## Roads not taken

| Way | Why not |
| --- | --- |
| a driver that calls the PDF driver and a scan driver | it holds the file and a network; a long file starts again at page 1, or the driver grows a state |
| the PDF driver asks a scan driver | the parser of hostile files gets a way out of its wall |
| drawing inside the scan driver | a second parser of hostile files, next to a credential ([0071](0071-ai-is-a-port-for-each-task.md)) |
| a block in the host's process that runs the loop | queue, store and money limit are each host's own; a helper for joining alone stays possible |
| a hosted reader takes the PDF | hosted only, and more than one page needs object storage |
| one page in one call, or all pages in a stream | the file sent once for each page; a cut stream and a long call are harder than a list to ask again (0068) |
| a list of every page with its facts | large for long files, and each host writes the rule again |
