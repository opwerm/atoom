# convert/pdf

The PDF driver of the [convert port](../docs/convert-port.md): a PDF goes in, the text of its pages comes out, and it names the pages that are pictures and draws them ([record 0075](../../docs/decisions/0075-pictures-of-pages.md)). The engine is [PDFium](https://pdfium.googlesource.com/pdfium/), compiled to WebAssembly and run by [wazero](https://wazero.io) through [go-pdfium](https://github.com/klippa-app/go-pdfium). The program is pure Go (no cgo) and there is no second program to install. It runs on Linux.

```
atoom-convert-pdf serve --socket /run/atoom/convert.sock
atoom-convert-pdf licenses
atoom-convert-pdf --version
```

`atoom.id/convert/pdf` is the library (`New`, `Handler`, `Close`). A program that uses it calls `RunChild` before anything else, because the driver starts itself again for each file.

## What an answer holds

- One piece for each page that has text, with the page number. A page with no text, or only white space, is left out; the numbers of the other pages stay right.
- `pages_total` is the number of pages of the file. `input_cut` is set when the file goes on after the last page read, because of the page limit. `text_cut` is set when text was left out at the text or output limit. A source with a `first_page` is read from that page, and `extent.first_page` always says the page that was read from; a page beyond the file is `schema`.
- `picture_pages` and `picture_text_pages` name the pages that are pictures ([below](#pages-that-are-pictures)).
- `text_unread` is set when the file holds, or may hold, text that the driver does not read on purpose ([below](#forms-and-annotations)). An answer with no piece and no `text_unread` says that the driver found no text.
- The engine is `pdfium`, its version is the PDFium branch of the module (`chromium/8111`), and `service` is what `--service` says (`local`).
- `build` is `pdfium/<branch> go-pdfium/<version> wazero/<version> rules/<number>`. The number goes up when the driver's own rules on the text change.

PDFium gives the text in the order that the file stores it. A file that stores its text out of order gives text out of order.

**A soft hyphen** (U+00AD) is taken out, so that a search finds the word; one at the end of a line joins the two halves. Ordinary hyphens stay, except that PDFium itself takes a hyphen at the end of a line for a word that was broken, and leaves it out.

**A page that fails** while others work is left out, with no mark. The file is `broken` when no page can be read, or when the first 100 pages all fail.

**Letters of a font that is not in the file** can be lost. PDFium then measures with a font of its own. In our test files, a piece of text that was drawn alone was left out when that font had no shape for its codes and the file gave no widths: a single Cyrillic letter in a font with no `/Encoding`, for example. The same letters drawn together with others, or with `/Encoding /WinAnsiEncoding`, were read. There is no mark.

## Forms and annotations

PDFium's text of a page does not hold what annotations show. The driver reads that from the file's dictionaries and puts it **after the text of its page**, one line for each value, from the top of the page to its foot and from left to right. So a value does not stand beside its label. At the text limit, the text of the pages comes first: values get only what the text of all pages that are read leaves of `--text-bytes`, and `text_cut` is set when some do not fit. Nothing is flattened or drawn into the page, and no JavaScript runs.

| In the file | In the text |
| --- | --- |
| a text field | its value, with an appearance or without one (`/NeedAppearances`); where the field has none, the value that its widget holds (below) |
| a checkbox or radio button that is on | the name of its state (`/AS`), such as `male`, where the name says something (below) |
| a choice list | the labels of the chosen options; a typed value that is no option as it is |
| free text | its contents |

A state that only says that the button is on is noise to a search, and is left out, with no mark: a name of digits alone, or `Yes`, `On`, `Off`, `True`, `False`, `X` or `Ja`, in any case. So a ticked box of that kind shows nothing, also where the form calls its states by number and keeps their words elsewhere.

The value is the one the file stores, not the formatted one that a script of the file may draw (a date, an amount).

Some programs make one field with several widgets that have no name of their own, and write a value on each widget and none on the field. By the rules of PDF such a widget is no field, and PDFium does not look at what it holds. The driver takes the value of the widget where the field has none, so each widget gives its own at its place. Where the field has a value too, the field's is taken, which is what a reader that draws the field from its value shows.

Left unread, and `text_unread` is set when there is something to leave:

- the value of a password field: the flags of the field or of the widget say that it is one;
- a field or free text that is hidden, not to be viewed, or of no size;
- comments: sticky notes, highlights and other annotations with contents;
- what only a drawing holds: a stamp or a signature with an appearance, and a text field or drop-down with no value whose appearance shows text ([below](#a-text-that-only-a-fields-drawing-holds));
- a form of XFA alone, whose pages only say that another reader is needed;
- a field that PDFium cannot find, as below a tree of fields that goes round, or whose type is two or more levels above it;
- the annotations of a page that would take a file past 50,000 annotations, the fields of a page that would take it past 10,000 widgets, and options of a choice list past 4,096.

Also not read, with no mark: the captions of push buttons, the targets of links, attached files, and the drawings of other annotations. Only the pages that are read are looked at.

#### A text that only a field's drawing holds

A field's appearance is the drawing that a person sees. The driver does not read it. It does look whether there is text in it, for a text field or a drop-down that is seen and has no value: none, an empty one or spaces, rich text alone, or a number or a list. Where there is, `text_unread` is set. A border, a background and an empty appearance set nothing, so a form that is not filled in is not marked. A password field is not looked at this way: a file is not meant to keep its value, and what its appearance shows stands for letters.

The appearances are looked at last, when the page text, every value and the [marks of picture pages](#pages-that-are-pictures) are sent, so they cost none of them. A child that ends in this look, as on a hostile drawing, has given all of those: the answer keeps them and sets `text_unread`. The look has a share of the time of its own, half of what the marks left. At most 100,000 drawn objects are looked at, and drawings in one another to a depth of 8. Past that, or when its time is used up, the mark is set, because the file may hold such a text. A large form can pass the first bound and be marked although nobody filled it in. When values were left out at a limit, no appearance is looked at. The mark is set then too, if such a field came before the limit; one that comes after it is not known, and the answer says only that text was cut.

Still not noticed, with no mark:

- a field whose drawing shows another text than its value, such as a formatted number: the value is taken;
- of two fields with one name, the value of one may be given for both;
- a value that is a number or a list, on a field with no appearance: it gives nothing;
- an appearance that PDFium cannot read, or whose text it gives no size, as it may with a missing font.

### What the form cannot cost

The child writes the text of all pages first and sends it off, and only then loads the pages with annotations again. So nothing in the annotations or the form can cost that text:

- The reading of annotations has **a share of the time**: half of the wall time and half of the CPU time that the page text left. When it is used up, it stops, keeps the values it has, and sets `text_unread`.
- If PDFium stops in it, or the child takes too much memory or time there in any other way, the driver answers with the page text and sets `text_unread`. The log says `text, annotations unfinished`.

Fields that PDFium's form must be asked about (choice lists, and fields with a parent) take longer the more fields the file has. On one page under the default limits, 5,000 of them were read in under 3 s; 10,000 with a parent took about the whole share of 7.5 s of CPU time, so that on a loaded machine it was used up before the last.

## Pages that are pictures

**The marks.** A page is in `picture_pages` when pictures cover at least a quarter of it and it has under 32 characters of text (white space not counted), and in `picture_text_pages` when they cover at least three quarters and it has 32 or more. What is covered is the union of the boxes of the image objects, those inside forms included, counted on a grid of 100 by 100 over the page's crop box. No picture is decoded for it, and the text of the annotations does not count. The child looks at the pages after it has sent their text and notes, so the marks can cost none of the text that was read; after the marks it [looks at the drawings of empty fields](#a-text-that-only-a-fields-drawing-holds). The pages with little text come first. Marking takes time before the answer leaves, at most half of what is left of `--wall` then: a caller whose deadline is shorter than `--wall` may get nothing, so a host sets its deadline above it. A child that ends while it marks, with such drawings still to be looked at, has both `marks_cut` and `text_unread`.

`marks_cut` says that a page may be missing from a list: the lists are full (8,192 numbers); the time ran out (the marks get half of the time that the annotations left); the memory could not grow; a page or the file holds more objects than are looked at (20,000 a page, 250,000 a file, forms 16 deep); or the child ended while it marked. The library keeps a handle of every object it was asked for, so the walk is bounded: a long book with much text on each page can have `marks_cut`. Reading it in parts (`first_page`) starts the bound anew.

**`Draw`** draws pages in a child of its own, under the same walls as a child that reads. A page is drawn in grey on white, its longer side the `max_side` asked (0: 2,048, or `--max-side` where that is less), with its annotations and form fields, as a PNG. A form of XFA alone is not drawn, and no JavaScript runs. A sticky note shows its icon, not its text.

**No picture shows a password.** What the text does not give as the value of a password field, or cannot tell from one (flags of the widget's own that cannot be read, a field of no known type that holds a value), is taken out of the page in memory before it is drawn: the whole widget, with its own drawing. One rule decides for the text and for the picture; for the picture the form is asked about every widget too, and a widget of no field that PDFium finds is not drawn at all. In a file that has widgets but no `/AcroForm`, the picture does not show the fields, while `Convert` gives their values. A page with more than 50,000 annotations or 10,000 widgets cannot be judged and is `failed_pages` with `page`. A file can still show a password where no password field is: in the text of the page, in a drawing of another annotation, in another widget of the same field that says it is none, or in a widget with a type of its own that does not name, as its parent, the field that lists it (the text gives such a widget's value too).

**The pixels are made from a hostile file.** The driver checks that each picture is a PNG of 8 bit grey with no chunk but `IHDR`, `IDAT` and `IEND`, right lengths and check sums and nothing after it; it does not decode the pixels. A host decodes them with care.

| A page that | is |
| --- | --- |
| comes out in one colour, and PDFium decodes every picture on it | in `blank_pages` |
| comes out in one colour, and a picture cannot be decoded, or the page holds more objects than are looked at (20,000, forms 16 deep) | in `failed_pages` with `picture` |
| PDFium cannot load or draw, or whose widgets cannot be judged | in `failed_pages` with `page` |
| cannot be decoded or drawn in the memory, or whose time runs out | the end of the answer: `bound` or `slow` when it is the first asked |

A damaged picture can decode to a part of a page or to noise with no error: **the driver cannot know that a picture is whole.** A host takes a marked page that comes back blank, or is read with no text, as not read.

An answer holds a first part of the pages asked: it ends at `--draw-bytes`, `--draw-wall` or the memory, and the host asks for the rest. A page that is not in the file is `schema`. The bounds of the objects looked at, to tell a blank page from one that cannot be decoded, are those of one page in a `Draw`.

**`Draw` shares the places of `--concurrency` with `Convert`.** One `Draw` can hold a place for `--draw-wall` (2 minutes), so slow files can make `Convert` answer `busy`. A host that must keep conversion free sets `--draw-wall` lower (such as `30s`), or `--concurrency` higher with the memory for it.

## Outcomes

| What happened | Answer |
| --- | --- |
| The file does not start with `%PDF-` | `kind` |
| A password is needed | `encrypted` |
| PDFium cannot read the file | `broken` |
| The child needed more memory than it may have, or the file is over the input limit | `bound` |
| The wall time or the CPU time ran out | `slow` |
| The child ended for another reason, and the self-test still passes | `killed` |
| The self-test fails, or a child cannot be made ready | `engine` |
| All places are taken | `busy` |

A child that ran out of memory or time, or ended in another way, **after** it sent the text of its pages is no refusal: the answer is that text, with `text_unread` ([above](#what-the-form-cannot-cost)).

The driver reads a small PDF of its own at start and after a child was killed for no known reason. While this fails, every file is `engine`. The next file tries the self-test again, and compiles a new PDFium if that fails too. Files that arrive while it is at work get `engine` at once.

## Settings

| Flag | Default | Meaning |
| --- | --- | --- |
| `--input-bytes` | 25 MiB | the largest file |
| `--pages` | 30 | the pages that are read; 0 is all |
| `--text-bytes` | 256 KiB | the text that is kept (at most 16 MiB) |
| `--output-bytes` | 1 MiB, or twice `--text-bytes` | the most the driver reads from a child |
| `--wall` | 20s | the longest one file may take |
| `--cpu` | 15s | the CPU time of one child, in whole seconds |
| `--memory-bytes` | 400 MiB | the data memory of one child; at least 208 MiB |
| `--concurrency` | 2 | the files read or drawn at once |
| `--draw-pages` | 32 | the most pages of one call of `Draw` (at most 256) |
| `--draw-bytes` | 32 MiB | the most bytes of pictures of one answer (17 to 128 MiB) |
| `--draw-wall` | 2m | the longest one call of `Draw` may take, with as much CPU time (at most a day) |
| `--max-side` | 4096 | the longest side of a picture, in pixels (at most 4096) |
| `--scratch` | the temporary directory | where the compiled PDFium is kept |
| `--service` | `local` | the `service` of every answer |
| `--allow-unconfined` | off | start on a host that has neither Landlock nor seccomp |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

**A host that raises `--input-bytes` for large files raises `--memory-bytes` too**: the whole file is in the memory of the child ([below](#what-bounds-the-memory-of-a-child)). Measured with made-up files of one large stream: under 400 MiB a file of 200 MiB was read and one of 300 MiB was `bound`; under 2 GiB files of up to 500 MiB were read. What a file needs beyond its own size depends on what is in it.

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`, `--allow-any-uid`) are those of [the socket guard](../../docs/socket-guard.md).

## How a file is read

The driver reads only the first bytes of a file. It holds the file in memory, in a file with no name (`memfd`). Nothing of it is written to disk.

For each file it starts itself again: a **child**, with an empty environment and a process group of its own. Before the child looks at the file, it

1. sets its limits: data memory, CPU time, no file may grow (size 0), 64 open files, no core dump, not dumpable (but on AWS Lambda, which refuses that, [with a setting](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open));
2. with **Landlock**, gives up the file system (it may only read the compiled PDFium), TCP, and signals and abstract sockets outside itself;
3. with **seccomp**, gives up, on every thread, the system calls that reading a file does not need.

Then it runs PDFium inside WebAssembly, with no directory of the host, and writes the text to a pipe. The driver kills the whole process group at the wall time and at the output limit, and takes nothing the child writes on trust: it checks the form, the order and the size of every record. It cannot check the text itself.

WebAssembly is the first wall: a fault in PDFium reads and writes only the memory of the module. The kernel is the second.

### The seccomp filter

It is a **deny list**, a few dozen calls in a small BPF program of our own ([`../confine/seccomp_linux.go`](../confine/README.md)):

- no new process (`fork`, `vfork`, `clone` without a thread, `clone3` answers "not there"), no program (`execve`), no way out of the process group (`setsid`, `setpgid`);
- no socket of any kind (`socket`, `connect`, `bind`, `sendto`, `sendmsg`, `io_uring`, ...), so no UDP and no UNIX socket;
- no signal, trace or memory of another process;
- no shared memory, message queues or semaphores, and no memory that the data limit would not count (shared anonymous memory, a mapping that grows as a stack, `memfd`);
- no way to become dumpable again;
- no open for writing, no new, removed or renamed file, no change of mode, owner, time or length;
- no mounts, namespaces, keys, BPF or `ioctl`;
- every call newer than `mseal`, and every call of the x32 ABI, answers "not there". A call of another architecture ends the process.

It is a deny list and not an allow list: an allow list must be measured for every Go version and every architecture, and one missed call ends good files. CI runs the tests of the filter on amd64 and on arm64.

What the filter leaves: the child can still **read**. With no Landlock, a child that is taken over could read a file that the driver's user can read, and return it as the text of the file.

### A host that lacks a part

Some kernels and container runtimes give no Landlock or no seccomp to a process, and a program that was built with cgo cannot use Landlock. There is one behaviour for each:

| The host lacks | The driver | What a child that is taken over could then do |
| --- | --- | --- |
| Landlock | starts, and warns in its log (`convert: no Landlock: ...`) | read the files of the driver's user |
| seccomp | starts, and warns in its log (`convert: no seccomp: ...`) | start processes that outlive the call, connect to UNIX sockets (the driver's own too), send UDP, change the mode of files |
| both | **does not start**, unless `--allow-unconfined` | all of that |

**AWS Lambda lacks both** (seen on real Lambda, 2026-12-27: Linux 5.10 without Landlock, and every `prctl` and `seccomp` answers `EPERM`). There the driver needs `--allow-memory-read-by-same-user` and `--allow-unconfined`. A child cannot ask to die with the driver either; it ends at its own bounds of time, and Lambda ends the environment when the driver ends.

`Confinement()` of the library says what the host has. That is found at start. A later child that cannot put up one of the walls that were there then does not read the file: the answer is `engine`.

The log has one line for each call: the outcome, the size, the pages and the time. When the engine cannot work, one more line says why (how the child failed before it read anything). Never a text, a name or a digest.

## What bounds the memory of a child

`memory_bytes` is **data memory** (`RLIMIT_DATA`), not address space. A limit on the address space (`RLIMIT_AS`) does not work here: the Go runtime and wazero reserve far more address space than they use. A child needed about 1 GiB of address space to start, and about 130 MiB of data memory.

Two things bound a child:

1. **The memory of the WebAssembly module has a maximum**: `memory_bytes` less 144 MiB (256 MiB by default). The file and everything PDFium makes of it live there. A file that needs more is `bound`.
2. **`RLIMIT_DATA` is `memory_bytes`**, for the whole child, the Go runtime included. `TestTheDataLimitBoundsAChild` proves it: a child that only allocates is stopped below the limit.

`GOMEMLIMIT` is also set, to half of `memory_bytes`. It only makes the Go runtime collect earlier; it bounds nothing.

PDFium needs about 250 bytes for each character of a page. Under the default limits a page of 900,000 characters is read; a page of 2,000,000 characters is `bound` (`TestOneVeryLongPage`; the conformance kit does not try one long page). PDFium often grows a buffer by doubling it, so a file can be `bound` although a little more than the limit would have been enough. A growth that is refused is not tried again with a smaller size (`TestARefusedGrowthIsNotTriedSmaller` holds that for the module in use). A host with a large `--text-bytes` also raises `--memory-bytes`.

### Memory of the container

At least *files at once* × (`memory_bytes` + `input_bytes` + 3 × `draw-bytes`) + 128 MiB, and at least 512 MiB. With the defaults that is 1,170 MiB: give it 1,280 MiB. A driver holds the pictures of a `Draw` and the encoded answer beside the child; 3 × is a margin over the about 2 × that was measured. The place of a call is free when its answer is made, not when it is sent: a host that asks again before it has read the answers adds 3 × `draw-bytes` for each answer still unread. With less, the kernel may kill a child, and a good file ends as `killed`. The driver cannot check this.

Compiling PDFium took about 340 MiB. It happens at start, and again when a driver brings its engine back. Then it runs in the place of one file, so the formula holds while `memory_bytes` + `input_bytes` is at least 340 MiB; below that, add the difference.

## The compiled PDFium

Compiling PDFium takes seconds. The driver does it once, at start, in a child, into a new directory below `--scratch`. It then takes the write bits away, and a child that reads a file can only read it. About 21 MB. `Close` removes it.

A driver that is killed leaves its directory. A driver holds a lock on its own, and at start it removes the directories of the same user below `--scratch` that nobody holds. If a cleaner takes the directory or changes its mode, the next file makes a new one.

The scratch must be writable and keep file modes: the driver does not start on one that does not. In a container with a read-only root it is a file system in memory (`--tmpfs /tmp`), of 64 MiB or more.

## Measured

On one x86-64 desktop, 25 December 2026, with 75 real documents:

| | |
| --- | --- |
| start (compile PDFium, self-test) | 3.4 s |
| one file, parent and child, default limits (30 pages) | median 0.21 s, 90 % under 0.41 s, most 0.75 s |
| one file, all pages (2,183 pages in all) | median 0.21 s, 90 % under 0.51 s, most 2.3 s |
| memory of the driver process | under 40 MiB |
| memory of one child, most (all pages) | 121 MiB, for a file of 20 MB |

Forms, measured on 25 December 2026 on a shared 32-core x86-64 machine under load, with files that a test makes: the child alone, all pages, without and with the reading of annotations.

| | without | with |
| --- | --- | --- |
| 3 pages, 180 text fields | 0.11 s, 55 MiB | 0.12 s, 56 MiB |
| 500 pages of text | 1.6 s, 70 MiB | 1.8 s, 70 MiB |
| 500 pages of text, 20,000 text fields (10,000 read) | 1.9 s, 82 MiB | 2.5 s, 99 MiB |
| one page, 10,000 text fields | 0.1 s, 58 MiB | 0.4 s, 69 MiB |
| one page, 20,000 links | 0.1 s, 59 MiB | 0.3 s, 68 MiB |

Drawing, measured on 26 December 2026 on a shared 32-core x86-64 machine under load, with files that a test makes. The most memory of the whole container (cgroup: the driver, its children, the file in the scratch directory), one call at a time; idle it is 25 MiB.

| File and call | Most |
| --- | --- |
| 6 grey A4 scans of 300 dpi (28 MiB), one page at side 2048 / 4096 | 194 / 262 MiB |
| the same, 6 pages asked at side 2048 / 4096 (at 4096 the answer ends after 2 pages, at `draw-bytes`) | 230 / 316 MiB |
| the same with each scan inside two forms, 6 pages asked at side 4096 | 302 MiB |
| 3 incompressible pictures of 4096 × 4096 (48 MiB), side 4096, `draw-bytes` 32 / 128 MiB | 406 / 416 MiB |
| 10 such pictures (160 MiB), `--memory-bytes` 1 GiB, `draw-bytes` 32 / 128 MiB | 631 / 840 MiB |
| 400 pages, 400 MiB, `--input-bytes` 420 MiB, `--memory-bytes` 1 GiB: `Convert` of all pages | 1,291 MiB |
| the same: `Draw` of 24 pages asked at side 2048 / 4096 (the answer ends at `draw-bytes`) | 945 / 964 MiB |

The file lives in the memory of the WebAssembly module, which is `memory_bytes` less 144 MiB: a host that raises `--input-bytes` raises `--memory-bytes` too. The 160 MiB file under the default memory is `bound`.

## Container

The image is made as the images of the other static drivers are (`deploy/release/Dockerfile.static.tmpl`). Run it with a read-only root, no network, no capabilities, no new privileges, a memory and process limit, a user that is not root, and a `/tmp` in memory:

```
docker run --read-only --network none --cap-drop ALL --security-opt no-new-privileges \
  --user 65532:65532 --tmpfs /tmp:size=64m,mode=1777 --memory 1280m --memory-swap 1280m --pids-limit 256 \
  --volume /run/atoom:/run/atoom ghcr.io/opwerm/atoom-convert-pdf serve --socket /run/atoom/convert.sock
```

The host must run as a user that may open the socket (`--allow-uid`, or `--socket-gid`). Two files at once run under one user. A child is not dumpable, so the kernel keeps its memory and its open files from the other child. A host that does not want to rely on that alone sets `--concurrency 1`.

`convert/pdf/container-test.sh` builds the image, runs it in this way and runs the conformance kit against its socket. It is run by hand; CI does not run it.

## Tests

- `go test ./...` in this directory (Linux): the driver with the built program; stand-in children that spin, allocate, write without end and crash, before and after they have sent the page text; hostile files that the test makes (a page tree that holds itself, a decompression bomb, amplified text, forms with trees of fields that go round or are very deep, too many fields, huge values); the conformance kit, also with the large answer.
- `convert/pdf/conformance.sh` (part of `just conformance`): the kit through the socket.

The kit judges the driver with its default settings. The case of the large answer needs more: a text limit over 4 MiB, and more CPU and wall time.

## Licences

atoom is MIT. The program also holds PDFium (BSD-3-Clause and Apache-2.0), go-pdfium (MIT), wazero (Apache-2.0) and others. Their notices are in [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES), inside the program (`atoom-convert-pdf licenses`), and in the packages.

When go-pdfium changes, a test fails until the PDFium version, the digest of the module and the notices are checked again.
