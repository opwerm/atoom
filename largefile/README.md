# largefile

The large file port: large files that are written once, put and read as streams, in a store that never replaces one ([record 0093](../docs/decisions/0093-large-files-are-a-port-of-their-own.md)). As a ConnectRPC contract (`atoom.largefile.v1alpha1`: `LargeFileService`, and `LargeFileDeleteService` which is off by default), its Go stubs, the Go library a driver and a host use, its documentation and a conformance kit. The [blob port](../blob/README.md) holds a whole object in one message; this port is for what does not fit one.

| Module | What it is |
| --- | --- |
| `atoom.id/largefile` | the port: the proto and the Go stubs (`gen/`); for a host `Put`, `PutPieces`, `Open`, `NewHasher`, `Refused` and `DeleteClient`; for a driver `Backend` and `NewHandler`, and to delete `Deleter` and `NewDeleteHandler` |
| `atoom.id/largefile/conformance` | [the conformance kit](conformance/README.md), with `largefile-conformance` |
| `atoom.id/largefile/fs` | [the driver for a local directory](fs/README.md): the library and its program `atoom-largefile-fs` |
| `atoom.id/largefile/s3` | [the driver for Amazon S3](s3/README.md): a library, served by [`atoom-aws`](../programs/aws/README.md) |
| `atoom.id/largefile/keep` | [what a host that keeps files needs](keep/README.md): the store for [`blob/copies`](../blob/copies/README.md), its largest speed, and reading from several stores |
| `atoom.id/largefile/postgres` | [the list of a host's files in its PostgreSQL database](postgres/README.md), the `keep.Files` ready made: a library |

The rules are in [the port page](docs/largefile-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

```go
h := largefile.NewHasher(0) // write the file to it, as it will be stored
sums := h.Sum()
err := largefile.Put(ctx, client, sums.File("files/7f3a"), source) // one chunk in memory, whatever the size
r, size, err := largefile.Open(ctx, client, "files/7f3a", 0, 0)    // or a range
```

**Built are steps 1 and 2 of the record, and of step 3 the delete service.** Step 1, released in 0.37.0: `Capabilities`, `Create`, `Read`, `Stat` and `List`. Step 2: [reading from several stores](keep/README.md#reading) in `keep`. Step 3, so far: [`Delete`](docs/largefile-port.md#deleting), the [`Keeper`](keep/README.md#the-keeper) and [the state in PostgreSQL](postgres/README.md); the one delete that `keep` orders is that of a bad copy it replaces, and nothing is deleted for good. Step 4: [uploads in pieces](docs/largefile-port.md#uploads-in-pieces), in both drivers, `keep`, `postgres` and the kit. Step 5: [a cache](docs/cache-design.md) in `keep`.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
