# embed/conformance

The conformance kit of the [embed port](../docs/embed-port.md): the cases every embed driver must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/embed/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client |
| Binary | `embed-conformance --socket PATH [--failed-check] [--failed-picture-check] [--busy-wait D] [--call-timeout D]`. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**, with no model: a vector is made of the SHA-256 of its text or picture. `cmd/plain` serves it on a socket; no release holds it |

The kit takes the limits from the driver's `Capabilities` and holds the driver to them. A case that does not apply to the driver as it was started is a `SKIP`, which is not a pass. The kit makes its own texts. A driver started with reference vectors that its server does not give is run with `--failed-check`, which holds it to the denial; one with such reference pictures with `--failed-picture-check`. The cases are in [docs/suite.md](docs/suite.md).

Dependencies: the port ([`embed`](../README.md)), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
