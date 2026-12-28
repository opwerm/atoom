# rerank/conformance

The conformance kit of the [rerank port](../docs/rerank-port.md): the cases every rerank driver must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/rerank/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client |
| Binary | `rerank-conformance --socket PATH [--failed-check] [--busy-wait D] [--call-timeout D]`. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**, with no model: a candidate scores the words of the question that it has. `cmd/plain` serves it on a socket; no release holds it |

The kit takes the limits from the driver's `Capabilities` and holds the driver to them. It judges the order of very plain texts, and no score by its value. A case that does not apply to the driver as it was started is a `SKIP`, which is not a pass. The kit makes its own texts. A driver started with a score check that its server does not pass is run with `--failed-check`, which holds it to the denial. The cases are in [docs/suite.md](docs/suite.md).

Dependencies: the port ([`rerank`](../README.md)), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
