# transcribe/conformance

The conformance kit of the [transcribe port](../docs/transcribe-port.md): the cases every transcribe driver must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/transcribe/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client; `Files` makes the test recordings of one media type |
| Binary | `transcribe-conformance --socket PATH [--busy-wait D] [--call-timeout D]`. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**, of a text format invented for the kit (`audio/x-atoom-plain`), in memory. `cmd/plain` serves it on a socket; no release holds it |

The kit takes the limits from the driver's `Capabilities` and holds the driver to them. A case that does not apply to the driver as it was started is a `SKIP`, which is not a pass: the large answer needs a `text_bytes` over 4 MiB, so run the suite a second time against a driver started so. The cases are in [docs/suite.md](docs/suite.md).

## A new media type

The kit uses no recording of a third party. A driver of another kind gives `Options.Files` a maker of its own:

| Method | The recording |
| --- | --- |
| `MediaType` | the media type, as the driver declares it |
| `Text(texts)` | a good recording of one stretch of speech for each text, and the time each segment must have |
| `Blank` | a good recording in which nothing is said |
| `Truncated(marker)` | a good recording cut where nothing can be recovered |
| `Garbled(marker)` | a good start and then bytes that mean nothing |

`marker` is a word the file must hold and no refusal may repeat.

Dependencies: the port ([`transcribe`](../README.md)), [`model`](../../model/README.md), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
