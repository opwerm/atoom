# largefile/conformance

The conformance kit of the [large file port](../docs/largefile-port.md): the cases every driver of it must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/largefile/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client |
| Binary | `largefile-conformance --socket PATH [--call-timeout D]`. The exit status is 0 only when no case failed |

The kit writes under a new prefix each run and leaves the files: the port has no delete. It needs a driver whose largest file is over about 12 MiB. The cases are in [docs/suite.md](docs/suite.md).

Dependencies: the port ([`largefile`](../README.md)), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
