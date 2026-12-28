# The convert port

A document goes in, its text comes out by page. Recordings are [the transcribe port](../../transcribe/docs/transcribe-port.md) ([record 0074](../../docs/decisions/0074-voice-is-a-port-of-its-own.md)). The contract is [`atoom.convert.v1alpha1.ConvertService`](../proto/atoom/convert/v1alpha1/convert.proto), the decision [record 0068](../../docs/decisions/0068-convert-is-a-port.md). The contract is `v1alpha1`: it may change.

A driver keeps nothing between calls. The host owns the queue, the try counts, the text and its deletion. The text comes from a file that may be hostile: a host treats it as data.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | the media types, the engine (name, version, model, service, instructions, generated), the limits in force, the `build` |
| `Convert` | a client stream: one `source` (size, media type, language hints), then the bytes in `chunk` messages; one answer: pieces, extent, engine, build |
| `Draw` | a client stream as `Convert`'s: the source with page numbers, then the bytes; one answer: a picture of each page. Only a driver that names `drawing` in `Capabilities` has it ([below](#pages-that-are-pictures)); another answers `unimplemented` |

## The stream

1. The first message is the `source`, and it comes once. A chunk first, a second source, a message with neither, or no message at all is `schema`.
2. The bytes follow in order. There must be exactly `size` of them: fewer or more is `schema`.
3. A message stays below the 4 MiB a server reads of one; `convert.ChunkBytes` is 1 MiB.
4. A driver may refuse after the source, before the bytes: a media type it does not read (`kind`), an empty file (`kind`), a file over `input_bytes` (`bound`), no free place (`busy`). A source with no media type is `schema`.
5. The driver starts its engine only when the request is closed, so a call that is cancelled while bytes are sent converts nothing. A cancelled call gets no answer and leaves the driver working.
6. The upload is bounded in time ([below](#the-time-of-an-upload)): a host that stops sending loses its place.

`convert.Send` looks at the context between two reads and gives up when it has ended. **One `Read` that blocks cannot be interrupted**: a host whose reader can block (a network file) gives the reader its own deadline. A reader that gives no byte and no error 100 times in a row is `io.ErrNoProgress`. A driver may refuse before it has all bytes; a success that comes then is an error of the call, since the reader was not read to its end.

## The time of an upload

The end of a call's context does not interrupt a read of the request, so a deadline alone does not free the place of a frozen host. **A driver serves itself through `convert.NewHandler`**, which sets a read deadline on the connection or stream (`http.ResponseController`):

| Bound (`convert.Upload`) | Default | What it ends |
| --- | --- | --- |
| `Max` | 10 minutes | the whole request; a call that names a shorter timeout gets that one |
| `Idle` | 30 seconds | one read that waits; behind `socket.Serve`, which hands on whole messages, one message must arrive within it |

A passed bound is `deadline_exceeded` with no reason. The bounds hold while the request is read and never cut the conversion. They work over HTTP/1.1 and HTTP/2; over HTTP/1.1 the server also ends the call's context when a read fails, and the answer is the same.

A host that sends a large file slowly (behind `socket.Serve`, less than one `ChunkBytes` message in `Idle`) sends smaller chunks, or the driver is started with a longer `Idle`.

**The digest is the host's.** The contract has no digest. The host hashes while it sends, and cancels the call when the digest is not the one it expects. With the Go helper, give `Send` a reader that returns an error instead of `io.EOF` at its end: it reads to the end before it closes the request.

## Outcomes

| Reason | Code | What the host does |
| --- | --- | --- |
| (an answer with pieces) | | keeps them |
| (an answer with no piece) | | keeps the empty text: the file was read and holds none, often a scan |
| `bound` | `failed_precondition` | never with this build; again after the limit goes up |
| `kind`, `encrypted`, `broken` | `failed_precondition` | never with this build |
| `slow` | `deadline_exceeded` | tries a limited number of times |
| `killed` | `aborted` | sends a sample, then tries a limited number of times ([below](#engine-and-killed)) |
| `busy` | `resource_exhausted` | tries later; not counted |
| `engine` | `unavailable` | pauses; not counted ([below](#engine-and-killed)) |
| `schema` | `invalid_argument` | a bug of the host |
| `reach` | `failed_precondition` | a bug of the host or of the wiring: the driver sends further than the call allows |
| `declined` | `failed_precondition` | the model or a filter would not answer; never with this build |
| `quota` | `resource_exhausted` | waits (`retry_after_ms`, when the service says) and slows down |
| `denied` | `permission_denied` | stops using this driver and tells a person |

The last four came with drivers that ask a model or a service ([record 0071](../../docs/decisions/0071-ai-is-a-port-for-each-task.md), section 4). A host of an earlier release reads them as an error that blames nobody.

A refusal holds no text, name or byte of the file. Only the reason blames a file: the code alone does not. An error with no reason (a cut connection, the caller's own deadline) blames nobody; a host still limits how often one file may end so, with a higher limit, because a file can take a driver down. `convert.Classify` sorts an error so.

`broken` is only a normal error exit of the engine. An engine that ends by a signal the driver did not send for a limit is `killed`.

### `engine` and `killed`

| Reason | Code | What happened | What the host does |
| --- | --- | --- | --- |
| `engine` | `unavailable` | the driver's engine or model server cannot work now: not reached, loading (503), 502, 504, or a failed self-check | pauses the task, never counts it against an input, and tells a person when it lasts |
| `killed` | `aborted` | the request got there, or the driver was at work on it, and failed with nothing to say why: 500 or another unknown status, a connection that broke, an unreadable or oversized answer | sends a small sample that it knows is good. If that fails too, it was the server: nothing is counted. Else counts it against the file and tries a limited number of times |

A power cut or a server stopped in the middle gives `killed` to an innocent file, so the sample comes first. The next call after a server died answers `engine` when the server is not reached; behind a forwarder that accepts a connection and then closes it, it can stay `killed`, which is why the host sends the sample.

**A driver of an earlier release** answers `engine` for both: while a host has one, it counts `engine` for each file too, with a high limit. **A host of an earlier release** of this port knows the word `killed` already.

### A limit for each file

**A host counts, for each file, how often it ended in `killed` or `slow`, and stops after a few:** it sets the file aside and tells a person. The limit for `slow` is higher than for `killed`. A file can be what makes a server fail or take long, and a host that waits for such a file without a limit sends it for ever, and pays for each try where the server charges.

## Where the file goes

`Capabilities.data` says how far a driver sends a file: its own machine, another machine of the host's owner, or a hosted service, with the destination and the regions as the driver's settings state them. `Source.allowed_reach` is the widest the host allows for this file, and `allowed_regions`, when set, holds a hosted driver to them.

- A driver that stays on its machine takes a source that names no reach: hosts of earlier releases keep working.
- A driver that leaves its machine refuses a source with no reach or a narrower one (`reach`), before the bytes.
- A driver of an earlier release says nothing in `data` and reads neither field.

## What a call cost

A driver that asks a model or a service puts `usage` on its answer and the price it was given in `Capabilities.price`. When the file had left the driver, a refusal carries an `Attempt` detail with the engine and what was counted (`convert.AttemptOf`): the service may bill it, so a host counts it against its money limit, also when `usage` is unset, which means not known. A driver of a parser sets none of this.

## The text

- Pieces come in the order of the file, each with its place: a `page` or a `section`. A place without text has no piece, and a piece's text is never empty.
- A `section` has a unit and a number. The units in use are `sheet`, `slide`, `body`, `header`, `footer`, `notes` and `comments` ([`convert/office`](../office/README.md#what-an-answer-holds) says what each holds). A host takes a unit it does not know for text of the file. `hidden` says that the program that made the file does not show the section, such as a hidden sheet or slide.
- The text is UTF-8 with no control character but line feed and tab. It holds none of the characters that turn the direction of text (U+202A to U+202E, U+2066 to U+2069), no byte order mark, word joiner, invisible operator or deprecated format character (U+FEFF, U+2060 to U+2064, U+206A to U+206F), no Hangul filler (U+115F, U+1160, U+3164, U+FFA0), no musical format character (U+1D173 to U+1D17A), no tag character (U+E0000 to U+E007F), no supplementary variation selector (U+E0100 to U+E01EF) and no line or paragraph separator (U+2028 and U+2029 become a line feed). `convert.Clean` does this; an ideographic variation sequence keeps only its base character. **Everything else stays**, among it other characters that show as nothing, such as the soft hyphen U+00AD and the joiners U+200B to U+200D, which some scripts need, and look-alike letters: a host still treats the text as hostile.
- `input_cut`: the file has more pages than were read. More pages than the limit is not a refusal.
- `text_cut`: text of what was read was cut at `text_bytes`, on a character boundary. `text_bytes` counts, for each piece, the bytes of its text, its language and the unit of its section, **and 128 more** (`convert.PieceBytes`) for its place, marks and framing. So many tiny pieces cannot make a large answer.
- `text_unread`: the file holds, or may hold, text that is not in the answer and that no cut explains: a part the driver leaves unread on purpose, such as the value of a password field, or one whose reading it gave up, such as a form too large for its time or a page on which a model only repeated itself; each driver's page says which. With no piece, it tells "not read" from "nothing there".
- An engine may repair a damaged file and return what it recovered. That is text, not a refusal, and it can be partial without a mark.
- A 0 in `extent` means not known: a driver whose engine does not say how many pages a file has leaves `pages_total` 0.

## Pages that are pictures

A scanned page holds a picture and no text. A driver with `drawing` in `Capabilities` draws such pages, and **the host** has them read by a driver of pictures, such as [`convert/scan-openai`](../scan-openai/README.md). No driver calls another ([record 0075](../../docs/decisions/0075-pictures-of-pages.md)). [`convert/pdf`](../pdf/README.md#pages-that-are-pictures) is a driver that draws.

### The loop of a host

1. **`Convert` the file.** Keep its pieces. The answer names the pages that may need reading: `picture_pages` (pictures cover at least a quarter of the page and it has under 32 characters of text) and `picture_text_pages` (pictures cover at least three quarters and it has 32 or more: a text layer over a scan, or a background). By default a host has the first list read and not the second. `extent.marks_cut` says that the lists, at most 8,192 numbers together, left some out.
2. **`Draw` the pages** (`convert.SendDraw`): the same file again, with the page numbers, rising, at most `drawing.pages`, and `max_side`, the longer side in pixels (0: the driver's default). `source.first_page` is not set.
3. **Ask for the rest.** An answer covers a first part of the pages asked, at least one: each is in `pictures`, `blank_pages` or `failed_pages`. `convert.Remaining` is what to ask next.
4. **Read each picture** with `Convert` of the scan driver: one page, one call, one place in the host's queue and money limit. Give it the `allowed_reach` and `allowed_regions` of the file: a picture of a page is the file's content.

### What a host keeps

For each page: its mark, the text of `Convert`, and the read text, **each with its `engine`, `build` and `text_cut`**, the usage and the tries.

- **A read text is added to the text of `Convert`, never put in its place**: `Convert`'s first, then the read one. A marked page can hold a few characters of exact text, such as a number or a stamp, and a model can get much of a scan wrong.
- The place of a read text is the page the host asked `Draw` for: a scan driver always says page 1.
- **A marked page that comes back blank, or is read with no text, is "not read, check", not "done".** A driver cannot know that a picture is whole: a damaged one can be drawn as nothing with no error.
- A page not drawn or not read says so beside the text of `Convert`.
- After a new `build` of the scan driver, the marked pages may be read again. After a new `build` of the drawing driver, `Convert` again; a page already read is not read again for that alone.

### The answer of `Draw`

| In the answer | What it says |
| --- | --- |
| `pictures` | the page, grey on white, upright, as a viewer shows it, `image/png`; no script of the file ran. A note shows only its icon, and no password field is drawn |
| `blank_pages` | the page came out in one colour, and the engine decoded what it holds |
| `failed_pages` | `page`: the engine cannot load it, or cannot draw it safely; `picture`: it cannot decode a picture of it |

When the driver's time, memory or bytes run out, the answer holds what is done and the host asks for the rest. Only when the **first** page asked cannot be done is the call refused (`bound`, `slow`, `killed`): that is about this page. A page beyond the file, a number twice, numbers that do not rise, more pages than `drawing.pages`, a side over `drawing.max_side` or a `first_page` is `schema`. Everything else of [the stream](#the-stream) and [the outcomes](#outcomes) is as for `Convert`, and the places are the same ones.

**The pixels are made from a file that may be hostile.** A driver checks the shape of each PNG (8 bit grey, no chunk but `IHDR`, `IDAT` and `IEND`), not what is in it: a host and a scan driver decode it with care, under a limit of memory. `convert.SendDraw` takes only an answer of a first part of the pages asked (`convert.ErrDrawnPages`).

`drawing.bytes` bounds the pictures of one answer. **A host raises its client's read limit for them** (`convert.DrawReadLimit`). Each call sends the whole file again.

### A long file in parts

`Convert` reads at most `limits.pages` pages from `source.first_page` (0 and 1: from the start; beyond the file: `schema`). `input_cut` says that the file goes on after the last page read: ask again from the next one, or, after `text_cut`, from the page that was cut. Pieces and marks carry the page numbers of the file. A driver that knows `first_page` says in `extent.first_page`, in every answer, the page it read from (1 when you asked 0). A driver that does not know it starts at page 1 and leaves `extent.first_page` 0. **So when you ask for a page above 1, take the answer only if `extent.first_page` is that page**; `convert.Send` does so and returns `convert.ErrFirstPage` otherwise.

## Build and limits

`build` changes with the engine, its version, its model and the driver's own rules, not with the limits. The host keeps `build` **and** the limits with every text and every refusal.

- After `build` changes, it may make everything again.
- After a limit goes up, it redoes only the files with `input_cut`, `text_cut`, `bound`, `slow` or `killed`: no other result can change.

Limits are the driver's settings, set at its start; 0 means that a limit does not apply. A host with two needs runs two instances.

## The size of the answer

The answer is one message, and the client limits what it reads. A Go client has no limit by default; the Rust client of `connectrpc` has 4 MiB. `text_bytes` is always set, from 1 byte to 16 MiB (a driver refuses to start otherwise), and by the rule above an answer stays within twice `text_bytes` and 64 KiB more, binary and JSON. **A host whose driver keeps more than 1.9 MiB of text raises its client's read limit** to that (`convert.ClientReadLimit`, which is never below 4 MiB).

## Who made the text

Every answer names its engine, and the host keeps all of it with every text, and the date:

| Field | What it says |
| --- | --- |
| `name`, `version` | the program or model service, as the engine itself reports it (a host's setting when it cannot say) |
| `model` | the exact model, with its version or digest; empty for a parser |
| `service` | where the engine ran, as the host named it in the driver's settings, such as `local`: it tells which files left the house |
| `instructions` | the version or digest of the instructions a language model got |
| `generated` | a model wrote the text, so it can hold words that are not in the file |

A piece may say how sure the engine is (`confidence`). It is the engine's own estimate. The driver only reports it.

## A host in Go

```go
client := convertv1alpha1connect.NewConvertServiceClient(socket.Client(path), "http://convert", call.ClientOptions()...)
res, err := convert.Send(ctx, client, &convertv1alpha1.Source{Size: size, MediaType: "application/pdf"}, file)
var read *convert.ReadError
switch {
case errors.As(err, &read): // the host's own file: the call was cancelled
case err != nil:
	class, reason := convert.Classify(err)
}
```

Give the context a deadline that fits the driver's `wall_ms`. A host of a large `text_bytes` adds `connect.WithReadMaxBytes(convert.ClientReadLimit(textBytes))`.

## A driver in Go

`convert.Gate` holds the rules of the stream, the input limit and the places, so that no driver writes them again:

```go
gate, err := convert.NewGate([]string{"application/pdf"}, limits) // convert.WithData for a driver that leaves its machine
// in the handler of Convert:
res, err := gate.Do(ctx, stream, func(src *convertv1alpha1.Source) (convert.Job, error) {
	return newStagedFile(), nil // Write takes the bytes, Convert runs the engine, Close removes the file
})
```

The driver supplies:

- the `Job`: where the bytes go, the engine, and the removal of what it holds. `Convert` returns the answer or `convert.Refuse(reason)`: `kind`, `encrypted`, `broken`, `slow`, `killed` or `engine`, `bound` for a limit that shows only while the file is read, and for a model or a service `declined`, `quota` or `denied`. A job that had already sent the file uses `convert.RefuseSent(reason, attempt)`. The gate keeps such a refusal only when the job returns it as it is, wrapped in nothing. Any other error, the refusal of another service too, reaches the host as `killed`, with nothing of its text or field path.
- its own wall time and the other limits of the engine; it stops when the context ends.
- `Capabilities`, with `build`, and the same engine and build on every answer.
- the text: `convert.Clean` and `convert.Cut` make it fit.
- its handler from `convert.NewHandler(driver, convert.Upload{})`, which bounds the upload and does not echo a request that cannot be read.
- its own isolation, when it reads hostile files ([record 0068](../../docs/decisions/0068-convert-is-a-port.md#isolation-of-a-driver-that-reads-hostile-files)), and its tests of `slow`, `killed` and `engine`, which the kit cannot order.

A driver that draws pages adds `convert.WithDrawing(drawing)` to its gate, names the same `drawing` in `Capabilities`, and serves `Draw` with `gate.Draw`, whose `open` gets the pages asked. Its `DrawJob` returns the answer, a refusal, or `convert.RefusePages()` for a page beyond the file; `convert.RefuseFirstPage()` is the same for a `Job` with a `first_page` beyond it. `convert.CutMarks` keeps the marks within their bound.

A place is held from the source until the job is closed, so a slow upload holds one, at most as long as [the bounds of the upload](#the-time-of-an-upload) allow. The gate itself sets no time: the bounds are the handler's.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
