# convert/office

The driver of the [convert port](../docs/convert-port.md) for Office files: docx, dotx, xlsx, pptx, odt, ods and odp go in, their text comes out. It reads them with Go's `archive/zip` and `encoding/xml`; there is no Office library and no LibreOffice ([record 0091](../../docs/decisions/0091-office-files-are-read-with-a-reader-of-our-own.md)). The program is pure Go (no cgo). It runs on Linux.

```
atoom-convert-office serve --socket /run/atoom/convert.sock
atoom-convert-office --version
```

`atoom.id/convert/office` is the library (`New`, `Handler`). A program that uses it calls `RunChild` before anything else, because the driver starts itself again for each file.

## What an answer holds

Every piece has a section with a unit and a number. There are no pages.

| In | Unit | Number | What a piece holds |
| --- | --- | --- | --- |
| a text document | `header`, `footer` | from 1 | each different header and footer, once |
| | `body` | 1 | the text: paragraphs, headings, lists, tables, text boxes |
| | `notes` | from 1 | footnotes and endnotes |
| | `comments` | from 1 | comments |
| a workbook | `sheet` | the place of the sheet, from 1 | the name of the sheet on a first line, then its rows and text boxes |
| | `comments` | the sheet's | the comments of that sheet |
| | `header`, `footer` | from 1 | each different one, once, at the end |
| a presentation | `slide` | the place of the slide, from 1 | the text of the slide |
| | `notes`, `comments` | the slide's | the notes and comments of that slide |

- A row is one line, with a tab between cells. A formula gives the result that the file stores; nothing is computed. A date or a time is shown as ISO 8601; another number is shown as it is stored, without the format of its cell.
- `hidden` marks a hidden sheet or slide. Hidden ones are read.
- Inserted text of tracked changes is read, deleted text is not.
- `text_unread` is set when the file holds a picture, a chart, a diagram or an embedded object, a chart sheet, or a formula with no stored result. A logo in a header sets it too.
- Not read, with no mark: the numbers and bullets of lists, what only a layout or a master slide shows, the header, footer, date and number of a slide or of its notes, the names of authors, the targets of links, document properties.
- The engine is `atoom-office`, its version that of Go, and `service` is what `--service` says (`local`). `build` is `atoom-office <go> rules/<number>`; the number goes up when a file can give another answer than before.

## Outcomes

| What happened | Answer |
| --- | --- |
| Not a zip, or a zip that is none of the seven kinds; the old binary doc, xls and ppt; rtf; docm, xlsm and other templates | `kind` |
| An encrypted document | `encrypted` |
| A broken zip or XML, a DTD or an entity, a target outside the package, doubled or overlapping entries, XML that is not UTF-8 | `broken` |
| Over a limit of the reader ([record 0091](../../docs/decisions/0091-office-files-are-read-with-a-reader-of-our-own.md#decision)), the input limit or the memory of the child | `bound` |
| The wall time or the CPU time ran out | `slow` |
| The child ended for another reason, and the self-test still passes | `killed` |
| The self-test fails, or a child cannot be made ready | `engine` |
| All places are taken | `busy` |

More text than `--text-bytes` is no refusal: the answer is cut and has `text_cut`.

## Settings

| Flag | Default | Meaning |
| --- | --- | --- |
| `--socket` | required | the UNIX socket to serve on |
| `--input-bytes` | 25 MiB | the largest file |
| `--text-bytes` | 256 KiB | the text that is kept (at most 16 MiB) |
| `--wall` | 20s | the longest one file may take |
| `--cpu` | 15s | the CPU time of one child, in whole seconds |
| `--memory-bytes` | 400 MiB | the data memory of one child; 128 MiB to 3 GiB ([memory](#memory)) |
| `--concurrency` | 2 | the files read at once |
| `--service` | `local` | the `service` of every answer |
| `--allow-unconfined` | off | start on a host that has neither Landlock nor seccomp |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`, `--allow-any-uid`) are those of [the socket guard](../../docs/socket-guard.md).

## How a file is read

The driver reads only the first bytes of a file, and holds the file in memory, in a file with no name. For each file it starts itself again: a child with an empty environment, limits of data memory and CPU time, no file may grow, Landlock with no file of the system to read, and a seccomp filter ([`convert/confine`](../confine/README.md)). The child reads the zip and the XML and writes the pieces to a pipe. The driver kills it at the wall time, cleans the text again and cuts it again.

A host with no Landlock or no seccomp gets the same behaviour as with [`convert/pdf`](../pdf/README.md#a-host-that-lacks-a-part): the driver warns, and without both it starts only with `--allow-unconfined`.

The log has one line for each file: the outcome, the size and the time. Never a text, a name or a digest.

## Memory

At least *files at once* × (`memory_bytes` + `input_bytes` + 8 × `text_bytes`) + 128 MiB: with the defaults 1 GiB is enough. A child needs far less than its bound for ordinary files: see the measurements in [record 0091](../../docs/decisions/0091-office-files-are-read-with-a-reader-of-our-own.md#measured).

The bound of a child (`RLIMIT_DATA`) counts what the Go program reserves and never touches, some 76 MiB before a file is looked at. So the least `--memory-bytes` is 128 MiB.

## Tests

`go test ./...` in this directory (Linux): the reader with files that the tests make, in several scripts, one for each feature and each attack; the driver with the built program and stand-in children; the conformance kit. `convert/office/conformance.sh` is part of `just conformance`.
