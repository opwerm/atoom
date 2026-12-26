# ask/conformance

The conformance kit of the [ask port](../docs/ask-port.md): the cases every ask driver must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/ask/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Config(setup)` is the configuration the driver is started with; `Dial` and `InProcess` make the client |
| Binary | `ask-conformance`, over a UNIX socket. The exit status is 0 only when no case failed |
| `plain` | a driver **for tests only**: it shows nothing to anyone, and whoever can call it can press its buttons. `cmd/plain` serves it on a socket; no release holds it |

The kit needs a second way in: a `Sink`, which says what was posted, presses a button as a person and can make the provider refuse or stay silent. A behaviour that a provider cannot be made to show is a `SKIP`, which is not a pass. The cases are in [docs/suite.md](docs/suite.md).

Dependencies: the port ([`ask`](../README.md)), [`sentence`](../../sentence/README.md) for the configuration, [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
