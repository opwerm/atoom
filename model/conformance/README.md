# model/conformance

The conformance kit of the [model port](../docs/model-port.md): the cases every model driver must pass, run through the driver's service. No case needs a model.

| | |
| --- | --- |
| Library | Go module `atoom.id/model/conformance`: `Run(ctx, client, options)` returns one `Result` for each case; `Dial` and `InProcess` make the client |
| Stand-in | package `standin`: an HTTP server on the loopback that takes the place of the service. It speaks the OpenAI shape and the kit's own `plain` shape; a mark in the material of a task (`standin.Mark`) says what it does |
| Binary | `model-conformance --socket PATH --standin 127.0.0.1:PORT [--token-file FILE]`. Start the driver with `http://127.0.0.1:PORT` as its address first. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**; with `plain.Faults` it is wrong on purpose, and the kit's tests show that each fault is caught. No release holds it |

The kit reads the limits and the reach from `Capabilities` and holds the driver to them. A case that does not apply is a `SKIP`, which is not a pass. To run every case, start the driver with a reach above `machine`, a `wall` of a few seconds and small limits. The cases are in [docs/suite.md](docs/suite.md).

A driver of another shape (Bedrock) adds that shape to `standin`.

Dependencies: the port ([`model`](../README.md)), [`common`](../../common/README.md) and [`socket`](../../socket/README.md).
