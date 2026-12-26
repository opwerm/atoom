# 0068. Converting a file to text is a port, `convert`

Status: accepted, 2026-12-25. Decided by the owner before this record: converters are ports and drivers of atoom, if the licence allows; PDF first; speech runs only on a separate GPU machine behind an HTTP address (`POST /v1/audio/transcriptions`, the OpenAI shape); 8 to 10 % wrong words in Dutch are accepted; text is derived, and a newer converter must be able to make it again; consumers share converters and never each other's data. The rest was proposed here and accepted with it.

Partly superseded by [0074](0074-voice-is-a-port-of-its-own.md): speech is not a driver of `convert` but of a port of its own, `transcribe`.

## Context

A consumer that makes files searchable needs their text. The first consumer has built a PDF helper: it starts `pdftotext` for one file under hard limits in a container of its own, and a worker keeps the queue. Its limits and isolation are finished and reviewed. A second archive needs the same converter, and later others: plain text, office files, scans, speech.

## Decision

`convert` is a port, `atoom.convert.v1alpha1.ConvertService`. The [draft contract](../../convert/proto/atoom/convert/v1alpha1/convert.proto) is part of this record. It knows no product and no archive ([0021](0021-drivers-know-no-deployment-shapes.md)). The first driver is [`convert/pdf`](../../convert/pdf/README.md), in Go. It takes over the limits and isolation of the first consumer's helper. Its engine is PDFium ([below](#the-engine)).

### The calls

- `Capabilities`: the media types, the engine with its real version and model, the limits in force, and a `build` string.
- `Convert`: a client stream. One message with the size, the media type and language hints; then the bytes in chunks. One answer.
- The answer holds pieces with their place (a page, a time span, or a numbered section such as a sheet), how much the file has and how much was read, two marks (`input_cut`: only the first pages or minutes were read; `text_cut`), the engine and the build.

**How the file gets to the driver.**

| | Bytes in one request | Stream (chosen) | A path or digest of a file the driver reads |
| --- | --- | --- | --- |
| 25 MB PDF | over the socket's 4 MiB read limit for one message; a host would raise it | works as is: the limit is per message | no copy |
| an hour of audio (about 11 MB as 24 kbit/s Opus, 115 MB as 16 kHz WAV) | the whole file in memory on both sides | small, steady memory | no copy |
| driver on another machine | yes | yes | no |
| what the driver can see | one file | one file | a directory that the host must fill and both must mount |

**A signed link** (a presigned URL) is the fourth way. It copies nothing through the host and suits large audio in S3 or R2, and hosted services that read from S3 themselves. But the driver then needs the network, which the isolation of a parser of hostile files takes away; it must accept links to named hosts only, or a wrong link makes it read something inside the network; and a file on a local disk has no link. So the stream is the way every driver has, and a link is an added member of `ConvertRequest.content` for a driver that says so in `Capabilities`. It comes with the first driver that needs it.

The path form copies nothing, but it makes a shared volume part of the port. The cost of the copy over a socket is not measured. The host hashes while it sends, and cancels the call when the digest is not the one it expects. A cancelled call gives no answer and leaves the driver working.

**The size of the answer.** The socket hosts limit a request message to 4 MiB; the answer is limited by the client. A Go client has no limit by default. The Rust client of `connectrpc` 0.9.1 has 4 MiB. So the answer stays one message, and **a host whose driver keeps much text raises its client's read limit** to at least twice `text_bytes` and 64 KiB more (room for the framing and for a JSON codec). So that this holds for many tiny pieces too, `text_bytes` counts 128 bytes for each piece besides its text, its language and the unit of its section. The port's page says so, `text_bytes` is always set, from 1 byte to 16 MiB, and the kit has a case. The other two ways: a cap of 3 MiB would cut long books; a server stream would make every host put the text together for a rare case.

Out of scope: descriptions or vectors of photos and video are not this port.

### Outcomes, kept apart

| Outcome | What the caller gets | What the host does |
| --- | --- | --- |
| text | pieces | keeps them |
| read, nothing in it (often a scan) | an answer with no piece | keeps the empty text; it is the list for a later OCR step |
| never with this build | `failed_precondition`: `bound` (too large), `kind` (not of this kind), `encrypted`, `broken` | stops; keeps the reason and the build |
| too slow | `deadline_exceeded`: `slow` | tries a limited number of times (three is what the first consumer does) |
| the engine was killed, and nothing says why | `aborted`: `killed` | tries a limited number of times, as for `slow` |
| no free place | `resource_exhausted`: `busy` | tries later; not counted |
| the driver is sick | `unavailable`: `engine` | waits; never counted against the file |
| the request is wrong | `invalid_argument`: `schema` | a bug of the host |

A refusal never holds text of the file. Only the reason blames a file. An error with no detail (a cut connection, the caller's own deadline) blames nobody; a host still limits how often one file may end so, with a higher limit, because a file can take a driver down. More pages than the limit is not a refusal: the first ones are read and `input_cut` is set.

`broken` is only a normal error exit of the engine. A child that ends by a signal the driver did not send for a limit (a crash, the kernel's memory kill) is `killed`.

**The rebuild.** `build` covers the engine, its version, its model and the driver's own rules, not the limits: those are in `Capabilities`. A host keeps both with every text and every refusal. After the `build` changes, it may make everything again. After a limit goes up, it redoes only the files with `input_cut`, `text_cut`, `bound`, `slow` or `killed`: no other result can change.

**Who made this text.** Every answer names its engine: the program and its version, the exact model, the service that ran it, the version of the instructions a language model got, and whether a model wrote the text (`generated`). The host keeps all of it with every text, and the date. So it can find each text of one model and make it again, see which files went to a hosted service, and warn a reader that a text may hold words that are not in the file. When a second engine makes the text again, the new answer names that engine; which of the two is kept is the host's decision.

### The host owns the queue, the retries and the text

A driver keeps nothing between calls. It only limits how many files it reads at once and says `busy`. Queues, leases, try counts, storage, deletion and the mark "untrusted" in front of a model belong to the host, which knows its data and its rules. So two archives can share a driver's image and never share data. They should run it apart: one running driver sees one archive's files.

### Limits are settings

The host sets them when it starts the driver. A host with two needs runs two instances.

| Setting | Default (mail) | Example for books (not measured) |
| --- | --- | --- |
| input | 25 MiB | 200 MiB |
| pages | 30 | 3,000 |
| output read from the engine; text kept | 1 MiB; 256 KiB | 32 MiB; 16 MiB |
| wall time; CPU time of the child | 20 s; 15 s | 5 min; 4 min |
| memory of the child | 400 MiB | 1 GiB |
| files at once | 2 | 1 |
| memory of the container, at least | 1 GiB; 1,280 MiB once a host calls `Draw` ([0075](0075-pictures-of-pages.md)) | 2.5 GiB |

`memory_bytes` is the data memory of the child, not its address space: the PDF driver needs about 1 GiB of address space to start and about 130 MiB of data.

The memory of the container must be at least *files at once* × (memory of the child + input) + 128 MiB, because the file lies in memory too. With less, the kernel kills a child and a good file ends as `killed`. The driver cannot check this, so its page must say it.

### Isolation of a driver that reads hostile files

**The PDF driver** parses nothing itself but the first bytes (`%PDF-`). It holds the file in memory, in a file with no name. For each file it starts itself again, with an empty environment and in a process group of its own. That child sets its limits (CPU, data memory, file size 0, 64 open files, no core dump), gives up the file system, TCP and signals to others with Landlock, gives up with a seccomp filter new processes and programs, sockets of every kind, other processes and changes of files, and only then runs PDFium, inside WebAssembly, on the file. The driver kills the group at the wall time or at the output limit, and checks the form and size of all the child writes; the text itself it cannot check. It reads a self-test PDF at start and after an unexplained kill (if that passes, the answer is `killed`; if not, it is `engine` until the self-test passes again). It logs outcome, size and time, and no text, name or digest.

A child has two walls: WebAssembly (a fault in PDFium reads and writes only the module's memory) and the kernel (Landlock, seccomp and limits). The filter is a deny list: an allow list would have to be measured again for every Go version and architecture, and one missed call would end good files. With one of Landlock and seccomp missing the driver runs and warns in its log at start: some hosts lack one, and the other and the container still hold. With both missing it does not start, unless the host says so. Neither stops a child from reading, when Landlock is missing. A child that needs more memory than it may have is `bound`: the module has a maximum, and the child knows when it was reached. A page that PDFium cannot read is left out; the file is `broken` when no page can be read.

**The container must give:** an image of its own; a user that is not root; a read-only root; one writable scratch in memory with a size limit; no capabilities and no new privileges; the default seccomp profile; a limit of memory and processes; no credential and no service-account token; no network, in or out, beyond the socket to the host, proven by a test and not only written down. A host must not link this driver into a process that holds credentials.

**Tested by:** the driver's tests with stand-in children that spin, allocate, write a file, start a process, write without end and crash; hostile PDFs (a page-tree loop, a decompression bomb, text that is amplified); and a script, run by hand, that runs the built image in a container with these settings, checks that it has no network and runs the kit. Two files at once run under one user: a child is not dumpable, which keeps it from the other. A host that does not want to rely on that alone sets one file at once.

### The engine

Decided on 2026-12-25 by the owner: **PDFium alone**. No Poppler, no judge between two engines, no fallback. It runs as WebAssembly through [go-pdfium](https://github.com/klippa-app/go-pdfium) and [wazero](https://wazero.io), in a Go program with no cgo. atoom publishes images and packages of it, with the notices of what it holds.

Measured before the decision, on 75 real documents (637 scored pages; quality is a score from 0 to 100):

| | PDFium | Poppler | PDFium, Poppler when it fails | Both, pick one |
| --- | --- | --- | --- | --- |
| quality | 98.34 | 97.78 | 98.38 | 98.39 |
| median time for each document | 0.25 s | 0.10 s | 0.52 s | 0.65 s |

- PDFium less Poppler is +0.56 points, with a 95 % range of -0.42 to +1.41: **PDFium is not proven better on average.** On the 73 pages where the two differ clearly, PDFium was better on 57 and Poppler on 16.
- Known weakness: files that store their text out of order (test files made for this: 80.0 against 96.9) and some designed brochures.
- A fallback can be added later, as a second engine behind the same port. It changes `build`, so a host can make the texts again.

### Licences

Facts from the licence texts of Poppler, which decided what atoom may ship:

- Poppler's README says it is licensed under the GPL, not the LGPL. The Xpdf code it came from is "version 2 or 3"; the Poppler changes to `pdftotext.cc` are "version 2 or later" ([README](https://gitlab.freedesktop.org/poppler/poppler/-/blob/master/README.md), [README-XPDF](https://gitlab.freedesktop.org/poppler/poppler/-/blob/master/README-XPDF), [pdftotext.cc](https://gitlab.freedesktop.org/poppler/poppler/-/blob/master/utils/pdftotext.cc)).
- [GPL 2.0](https://www.gnu.org/licenses/old-licenses/gpl-2.0.html), section 3: who passes on the program in binary form also gives (a) the complete corresponding source, or (b) a written offer of it, valid three years, or, only when not commercial, (c) the offer that was received. Source offered from the same place as the binary counts.
- [GPL 3.0](https://www.gnu.org/licenses/gpl-3.0.html), section 6(d): the source may be on another server, also a third party's, with clear directions next to the binary; who passes on the binary stays responsible that it stays there.
- Both say that putting separate works on one medium (GPL 2.0 section 2, "mere aggregation"; GPL 3.0 section 5, "aggregate") does not put the other works under the GPL.

So an image with `pdftotext` must carry the licence text and the copyright notices, and the exact source of the Poppler build in it (and of every other copyleft package in it) must be offered in one of those ways. A label on the image is not enough, and removing `/usr/share/doc` removes what must stay.

The FSF's [FAQ](https://www.gnu.org/licenses/gpl-faq.html#MereAggregation), which is its opinion and not the licence, says that pipes, sockets and command-line arguments are normally used between two separate programs, unless what they exchange is intimate, and that judges decide. Here a file goes in and plain text comes out.

**A Poppler driver, if there ever is one** (decided on 2026-12-25): atoom would release it as it releases others (MIT binary, packages) and a Dockerfile recipe, and publish **no image that contains Poppler**. The binary of `pdftotext` would come from the public repository `opwerm/poppler-image`, with the complete source of each release, or from a distribution. A lawyer is then needed to confirm that the MIT driver and `pdftotext` stay separate works, and how the source is offered.

PDFium is BSD-3-Clause and Apache-2.0 ([LICENSE](https://pdfium.googlesource.com/pdfium/+/main/LICENSE)), go-pdfium MIT, wazero Apache-2.0: atoom ships them, and their notices [travel with the program](../../convert/pdf/THIRD_PARTY_NOTICES).

| Other engine | Licence | In one sentence |
| --- | --- | --- |
| Apache PDFBox | Apache-2.0 | good text, but it needs a Java runtime |
| pdf.js | Apache-2.0 | needs a JavaScript runtime |
| MuPDF | AGPL-3.0 | stricter than Poppler |

### Later drivers fit without a break

| Driver | Takes | Place of a piece | New in the contract | Own points |
| --- | --- | --- | --- | --- |
| plain text | `text/*` | none | nothing | finding the character set; `kind` for binary data |
| office | documents, sheets, slides | page, section or none | nothing; a new unit is a new word | zip bombs: a limit on unpacked size |
| OCR (Tesseract or PaddleOCR, both Apache-2.0) | pictures, scanned PDF | page | nothing; `languages` is there | seconds for each page; a PDF page must be drawn first |
| speech over HTTP | audio | time span | nothing | below |

The speech driver parses nothing. It sends the file to the address the host gives and needs the network for that one address only. From a test of whisper.cpp on a small GPU board: with `verbose_json` the whole-text field was cut inside words, so the driver joins the segments; silence gives empty text only when the server runs voice detection; an unreadable file gives HTTP 500, so the driver sends a known sample before it says `broken`; two requests run one after the other, so the driver says `busy`; a minute of speech took 4 to 5 s, so an hour is about 5 minutes and limits and deadlines are in minutes. That server has no login: a network rule is its only wall.

A piece may say how sure the engine is (`confidence`) and, for speech, how likely it is that nobody spoke (`no_speech`). Both are optional and are the engine's own estimates. The driver only reports them: whether a poor answer is worth a second engine is the host's decision, because a second engine may be a hosted service and the host must choose what leaves its machines. From whisper.cpp's `verbose_json` the driver takes `exp(avg_logprob)` and `no_speech_prob` of each segment (read in its source, not measured).

When the caller goes away or its deadline passes, the speech driver closes its connection; whisper.cpp then stops the work (read in its source, not measured).

A new limit or a new kind of place is an added field or `oneof` member, which breaks nothing.

### The conformance kit

A Go program that speaks the contract. It makes its own test files (no third-party file) for each media type a driver declares. Every driver must pass:

| Group | Cases |
| --- | --- |
| capabilities | media types, engine name and version, limits and build are set; the same answer twice |
| text | known words, on the right pages or times; pieces in order; the engine and build of the answer are those of `Capabilities` |
| empty | a file with nothing in it gives no piece and no error |
| never | empty input, another kind, a truncated file, random bytes after a good start, encrypted, one byte over the input limit |
| marks | one page more than the limit: `input_cut`; text over the limit: `text_cut`, valid UTF-8 |
| request | no source first; two sources; a source with no media type; fewer or more bytes than `size`: all `schema` |
| hygiene | no control characters, direction controls, byte order mark or line separators in text; a marker word in a bad file appears in no refusal |
| calls | a call cancelled while bytes are sent, and one cancelled while the engine runs, give no answer, and the next good file works; a host that stops sending half way loses its place at its deadline; many calls at once give answers or `busy`, at least one `busy` when the uploads held open fill the places, never a wrong refusal; after every bad file a good file still works |
| large answer | with `text_bytes` over 4 MiB and the client's limit raised, a text over 4 MiB arrives whole (run when the driver is started so) |

`slow`, `killed` and `engine` cannot be ordered over a socket. A driver's own tests hold them, and the isolation tests above.

## Settled while building the kit

What the text above and the contract left open, chosen as small as possible:

- A source with no media type is `schema`. A media type the driver does not declare is `kind`.
- A file of 0 bytes is `kind` for every driver, so no driver reads an empty text file as an empty text.
- A driver takes the file's place at the source, before its bytes, and says `busy` then. A slow upload so holds a place, and the context's end does not interrupt the read of a frozen one: every driver serves itself behind a read deadline (`convert.NewHandler`), the shorter of the call's timeout and 10 minutes, and 30 seconds with nothing arriving. It does not cut the conversion.
- A driver's refusal reaches the host only when the job made it for its own file and returned it as it is. The refusal of another service a driver asks is `engine`.
- The text also loses the direction controls and the byte order mark, and line and paragraph separators become line feeds. The joiners stay.
- An engine may repair a damaged file and return what it recovered; that is text, not a refusal, and can be partial without a mark. The kit's truncated file is one of which nothing can be recovered, and is refused.
- The kit judges a driver with a `text_bytes` of at least 1024.
- The kit judges a call in a certain state only when the driver has shown that state by saying `busy` with its places held, not after a sleep. A driver that never says `busy` therefore fails the cases of cancelled and stalled calls too.
- The kit's `input_cut` case covers the page limit. The time limit (`duration_ms`) has no case until the kit can make audio.
- The kit's large answer case is a skip, not a failure, for a driver started with a smaller `text_bytes`; the suite is run a second time for it.

## Added for forms (2026-12-25)

A fault was reported: a PDF whose text was in the fields of a form gave an empty answer, which a host could not tell from a file with no text.

- The PDF driver reads field values and free text from the dictionaries, after the text of each page. Flattening the page first was tried and left: it appends at the end of the page all the same, drew a field that is not to be viewed and the appearance of a password field, and drew nothing for a field with no appearance unless PDFium's view of the page was made first.
- A widget with no name of its own, below a field with no value, may hold the value itself. PDFium's form does not look there, so the driver does: the field's value is taken where there is one, and the widget's otherwise. A password flag on either one keeps the value out.
- A field's appearance is not read. For a text field or drop-down with no value it is only parsed, after every value is sent, to set `text_unread` where it shows text. Reading the drawn text was built and left: it needs flattening, is much more code on hostile input, and could put wrong letters in place of a right value.
- The extent has a third mark, `text_unread`: the file holds, or may hold, text that the driver leaves unread on purpose or gave up reading. It is an added field. No existing one says it: `text_cut` and `input_cut` are limits that a host raises and then converts again.
- The child sends the text of all pages before it looks at annotations, and gives their reading half of the time that is left. Whatever ends the child there, the answer is the page text, so the reading of forms cannot make a file worse than it was without it.

## Choices for the owner

| Question | Proposed | Pro | Contra |
| --- | --- | --- | --- |
| Which PDF engine? | PDFium alone (decided by the owner on 2026-12-25, [above](#the-engine)) | one engine to hold and to update; atoom may ship it | weaker on text stored out of order |
| How does the file reach the driver? | As a stream, which every driver takes. A signed link (a presigned URL) later, as a second way that a driver may offer | the stream works across machines and for files on a local disk, and a driver with no network can read hostile files | one copy of each file; a link saves it for large files that already are in S3 or R2 |
| Are "never" results tried again after a change of build? | Yes, the host may | a newer engine fixes old files | rebuild work |

## Consequences

- A new directory `convert/` with the contract, its stubs, a page, a kit and the `pdf` driver. Nothing that exists changes.
- The first consumer replaces its helper and its socket protocol, and keeps its worker: queue, staging and tries.
- The contract starts at `v1alpha1`: the second consumer may change it.

## What is not known or not measured

- The books limits, and large files under them. The PDF driver needs about 250 bytes of memory for a character of a page, so a very large page is `bound`.
- The PDF driver on arm64.
- The cost of streaming over the socket, and a call of many minutes over it. No port of atoom has a client stream yet.
- Speech on recordings of real life (noise, several speakers, mixed languages), an hour in one request, and the largest upload of the server. The HTTP shape does not report the server's version, so `version` and `model` are the host's settings.
- OCR quality in Dutch and Russian; the engine for office files.

## Roads not taken

| Road | Why not |
| --- | --- |
| Each archive keeps its own converter | two sets of limits and isolation for hostile files |
| A queue inside the port | the driver would then hold a host's data and its rules |
| One driver process for all kinds | the parsers of one kind would share a process, its image and its rights with all others |
| Poppler as the first PDF engine | GPL: atoom could not ship it in an image; its quality is not better on the measured documents |
| Both engines and a choice between their texts | 0.05 points over PDFium alone, 2.6 times the time, two engines to isolate and update |
| PDFium with cgo | the driver would be a C++ parser with no wall of WebAssembly, and no cross-compiled pure Go binary |
| Outcomes as a status field in the answer | atoom's ports refuse with `Refusal`; a status field is easy to read as success |
| A server stream of pieces | only the longest books pass 4 MiB, and there the client raises one limit; with a stream every host puts the text together and must treat a cut stream as no answer |
