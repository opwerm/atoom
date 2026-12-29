# largefile/conformance

The conformance kit of the [large file port](../docs/largefile-port.md): the cases every driver of it must pass, run through the driver's service. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/largefile/conformance`: `Run(ctx, client, options)` runs the cases and returns one `Result` for each; `Dial` and `InProcess` make the client |
| Binary | `largefile-conformance --socket PATH [--delete] [--call-timeout D]`. The exit status is 0 only when no case failed |

**Deleting.** `Options.Delete` is a client of the delete service where the driver's files are (`DialDelete`, `InProcessDelete`), and `Options.Deletes` says that the driver was asked to serve it. Without, the kit holds the driver to refusing every delete; with it (`--delete`), to the delete service. `Options.Lock` puts a file under a lock of the store; a driver without it cannot show `locked` (the binary never can). A case that a run cannot hold the driver to is `SKIP`, with the reason (`Result.Skipped`). Without `Options.Delete` every case of deleting is skipped.

The kit writes under a new prefix each run and leaves files behind. It needs a driver whose largest file is over about 12 MiB. The cases are in [docs/suite.md](docs/suite.md).

Dependencies: the port ([`largefile`](../README.md)), [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
