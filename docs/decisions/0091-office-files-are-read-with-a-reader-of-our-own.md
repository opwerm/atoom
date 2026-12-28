# 0091. Office files are read with a reader of our own

Status: accepted, 2026-12-28 (the owner's decision). Built, in 0.37.0. It adds the driver `convert/office` to [0068](0068-convert-is-a-port.md), with the walls of [its isolation](0068-convert-is-a-port.md#isolation-of-a-driver-that-reads-hostile-files).

## Context

An archive holds text documents, spreadsheets and presentations, in Office Open XML (docx, dotx, xlsx, pptx) and in OpenDocument (odt, ods, odp). Both are a zip of XML parts. A host needs their text, not their look, and the files may be hostile.

| | LibreOffice | An Office library | Go's `archive/zip` and `encoding/xml` (chosen) |
| --- | --- | --- | --- |
| formats | all, the old binary ones too | usually one family each | the seven above |
| size | hundreds of MB in the image | a few MB, with its dependencies | nothing new |
| attack surface | a whole office suite, in C++ | another project's parser and its choices | a memory safe parser, and rules of our own |
| limits | from outside only | where the library has them | checked while reading |
| cost to us | updates of a large program | a dependency to watch | the rules of each format are ours to write and keep |

## Decision

1. **`convert/office` reads the files itself**, with the standard library. No Office library and no LibreOffice. It takes the text and nothing of the layout.
2. **A file is known by its bytes**, never by its name or the media type said. An encrypted Office file, a compound file with an `EncryptedPackage`, is `encrypted`, as is an OpenDocument file that says it is encrypted. Every other compound file, such as doc, xls and ppt, is `kind`, and so are rtf, docm, xlsm and the other templates.
3. **Read, in reading order:** paragraphs, headings, lists, tables with a tab between cells, footnotes, endnotes, comments, text boxes, headers and footers once for a file, slides in the order of the presentation with their notes, sheets in the order of the workbook. A formula gives the result that the file stores; nothing is computed. A date is shown as a date (ISO 8601). Hidden slides and sheets are read. Inserted text of tracked changes is read, deleted text is not. Of `mc:AlternateContent` one branch is read.
4. **A place is a section** with a unit: `body`, `header`, `footer`, `notes`, `comments`, `sheet` or `slide`, and a number. `Section` gets `hidden` for a hidden sheet or slide. A page has no meaning in a file that is not laid out, so `pages` is 0 and `first_page` is not taken.
5. **What is left out sets `text_unread`:** pictures, charts, diagrams, embedded objects, chart sheets and a formula with no stored result. The driver cannot know whether a picture holds text, so a logo sets it too. No picture is drawn or given out.
6. **Left out with no mark:** the numbers and bullets of lists, which the file does not store as text; what only a layout or a master slide shows; the header, footer, date and number of a slide or of its notes; number formats other than dates; the names of authors; the targets of links; document properties.
7. **The walls are those of `convert/pdf`**, moved to a module of their own, `convert/confine`: a child for each file, with limits of data memory and CPU time, Landlock (which here forbids every read of the file system) and seccomp. Go's parsers are memory safe, so a fault is not likely to give an attacker the child; memory and time still need a bound that a fault of ours cannot lift. There is no WebAssembly wall.
8. **Every limit is checked while reading**, never taken from the sizes that the zip claims:

| Limit | Value | Past it |
| --- | --- | --- |
| entries of the zip | 10,000 | `bound` |
| unpacked bytes of one part, of all parts read | 128 MiB, 256 MiB | `bound` |
| unpacked for one packed byte, after the first 8 MiB of a part | 200 | `bound` |
| elements inside each other | 256 | `bound` |
| elements, attributes of all parts | 10 million, 20 million | `bound` |
| one tag or run of text | 16 MiB | `bound` |
| text | `--text-bytes`, 256 KiB | `text_cut` |
| wall time, CPU time, data memory of the child | 20 s, 15 s, 400 MiB | `slow`, `slow`, `bound` |

A file is `broken` when it has a DTD or an entity of its own, a relationship target outside the package, two entries of one name or entries that overlap, or XML that is not UTF-8. A relationship to an outside address is passed over: nothing is opened but the file itself, and no name in it is a path on a disk. An error and a log say nothing of the content of a file.

## Consequences

- A rule of a format that the reader does not know gives less text, or text in another order, with no error. The reader's `rules` number is in `build`, so a host reads files again after a better reader.
- The old binary formats need another driver, if they are ever needed.
- A host that wants the text of pictures inside a file has no way to get it from this driver.
- `convert/confine` serves the next driver that reads hostile files.

## Measured

On one shared 32-core x86-64 machine, 28 December 2026, with made-up files, the child alone:

| File | `--text-bytes` | Time | Peak memory |
| --- | --- | --- | --- |
| docx of 10 MB | 256 KiB (cut) | 0.02 s | 25 MiB |
| docx of 10 MB | 16 MiB (cut) | 0.9 s | 100 MiB |
| xlsx with 200,000 cells, 1.7 MB | 256 KiB (cut) | 0.18 s | 20 MiB |
| xlsx with 200,000 cells, 1.7 MB | 16 MiB (all 2.3 MB of text) | 0.65 s | 30 MiB |

The driver took 10 MiB at rest and 110 MiB at most, with those two files through the socket at `--text-bytes` 16 MiB, one at a time.

**Tried with real files:** 22 public test files of [Apache Tika](https://github.com/apache/tika), written by Office, OpenOffice and others: text documents, spreadsheets and presentations, three of them with a password. The three gave `encrypted`, and 16 gave text. The other three, all presentations, gave no text: in two the only text of their own is on a layout or a master slide, which is left out with no mark (6), and the third holds only an embedded file, which set `text_unread`. The text in the parts of every file was compared with what the reader gave, and all that was missing is of a kind that this record leaves out. No OpenDocument presentation with text on its slides was among them.

## Roads not taken

- **LibreOffice in a container.** It reads more, and a fuller text of odd files. It is large, and a hostile file then meets far more code.
- **Reading layouts and master slides.** Their text repeats on every slide and is mostly the frame of a template.
- **Cached values of charts.** They are text in the file, but without the chart they say little. It can be added later.
