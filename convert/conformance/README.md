# convert/conformance

The conformance kit of the [convert port](../docs/convert-port.md): the cases every convert driver must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/convert/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client; `Files` makes the test files of one media type |
| Binary | `convert-conformance --socket PATH [--busy-wait D] [--call-timeout D]`. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**, of a text format invented for the kit (`text/x-atoom-plain`), in memory. `cmd/plain` serves it on a socket; no release holds it |

The kit takes the limits from the driver's `Capabilities` and holds the driver to them. A case that does not apply to the driver as it was started is a `SKIP`, which is not a pass: the large answer needs a `text_bytes` over 4 MiB, so run the suite a second time against a driver started so. The cases are in [docs/suite.md](docs/suite.md).

## A new media type

The kit uses no file of a third party. A driver of another kind gives `Options.Files` a maker of its own:

| Method | The file |
| --- | --- |
| `MediaType` | the media type, as the driver declares it |
| `Text(texts)` | a good file of one part for each text, and the place each piece must have |
| `Blank` | a good file with nothing in it |
| `Truncated(marker)` | a good file cut where nothing can be recovered: also an engine that repairs what it can finds no text |
| `Garbled(marker)` | a good start and then bytes that mean nothing |
| `Encrypted(marker)` | a file that needs a password; nil when the kind has none |

`marker` is a word the file must hold and no refusal may repeat.

The case `one_page_more_than_the_limit_is_input_cut` covers a page limit. A limit on time (`duration_ms`) has no case yet: it comes with the first maker of audio.

Dependencies: the port ([`convert`](../README.md)), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
