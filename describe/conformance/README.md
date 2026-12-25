# describe/conformance

The conformance kit of the [describe port](../docs/describe-port.md): the cases every describe driver must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/describe/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client |
| Binary | `describe-conformance --socket PATH [--busy-wait D] [--call-timeout D]`. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**, with no model: it says a picture's width and height. `cmd/plain` serves it on a socket; no release holds it |

The kit takes the limits from the driver's `Capabilities` and holds the driver to them. A case that does not apply to the driver as it was started is a `SKIP`, which is not a pass. The kit makes its own pictures. The cases are in [docs/suite.md](docs/suite.md).

Dependencies: the port ([`describe`](../README.md)), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
