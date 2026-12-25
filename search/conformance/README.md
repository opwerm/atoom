# search/conformance

The conformance kit of the [search port](../docs/search-port.md): the cases every search driver must pass, run through the driver's two ConnectRPC services. A driver passes the suite or it is not a driver.

| | |
| --- | --- |
| Library | Go module `atoom.id/search/conformance`: `Run(ctx, clients, options)` runs the cases and returns one `Result` for each; `Declaration()` is the declaration the driver under test is started with; `Dial` and `InProcess` make the clients. Package `model` is the port in plain memory, the other side of every comparison |
| Binary | `search-conformance --socket PATH [--read-socket PATH] [--seed N] [--queries N]` runs the suite against the driver that serves on those UNIX sockets; `--print-declaration` writes the declaration. The exit status is 0 only when every case passed |

```sh
search-conformance --print-declaration > /tmp/search.json
search-sqlite serve --declaration /tmp/search.json --db /tmp/search.db --socket /tmp/write.sock --read-socket /tmp/read.sock &
search-conformance --socket /tmp/write.sock --read-socket /tmp/read.sock
```

Everything the kit writes to the driver it also writes to its model, and every answer of the driver is held to the model's: the hits with their places, the counts, the marks, and the refusals with their paths. The cases also say what the answer is, so the model is held to something too, and the kit's own test runs the suite against the model. The last case writes made-up documents and asks random queries; its result names the seed, and `--seed` repeats the run.

The suite works in scopes with a random name and takes its documents out at the end, so it can run beside other data of the same declaration. The cursors of its scopes stay. The cases are in [docs/suite.md](docs/suite.md).

The words come from [`search/words`](../words/README.md), as they do in the drivers. So the kit does not judge the words library; it judges that every driver makes the same thing of what the library says.

Dependencies: the port ([`search`](../README.md)), its words library, [`common`](../../common/README.md) for the refusals and [`socket`](../../socket/README.md) for the clients.
