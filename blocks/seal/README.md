# blocks/seal

The `seal` block ([record 0008](../../docs/decisions/0008-blocks.md)): data keys per purpose and scope, wrapped through the [key port](../../key/docs/key-port.md) and kept in the [store port](../../store/docs/store-port.md); values sealed and opened under them, keyed hashes, and signing by purpose. It moved from sluis key@ ([record 0013](../../docs/decisions/0013-what-moves-from-sluis.md)). It is built from the two ports and nothing else: no backend code, its dependencies passed in by its host, the rules supplied by its host. The page is [docs/seal-block.md](docs/seal-block.md).

| | |
| --- | --- |
| Contract | `atoom.seal.v1alpha1.SealService` ([seal.proto](proto/atoom/seal/v1alpha1/seal.proto)): `Capabilities`, `Seal`, `Open` (batched), `Mac`, `Sign`, `SignWrapped`, `RevokeWrapped`, `PublicKey`, `Rotate`, `Erase`, `Rewrap`, `MarkCompromised`; Go stubs in `gen/` |
| Library | Go module `atoom.id/blocks/seal`: `seal.New(ctx, seal.Options{Keys, Items, Purposes, Rules, Installation, ...})` returns the block; `Block.Handler()` is the ConnectRPC handler, to mount in-process (`socket.InProcess`) or on a socket (`socket.Serve`); `seal.KeyPurposes` is the block's declaration to its key driver |
| File of the wraps | package `wrapsfile`: `Export` writes the proven wraps and marks of a store to a file, `Read` checks it with no private key and no store, `Import` loads it into an empty store and `Abort` takes that back; while an import is not finished the block refuses to serve from the store ([docs/wraps-file.md](docs/wraps-file.md)) |
| Kit | package `conformance` (`conformance.Run(ctx, client, out)`, with the kit's `Purposes()` and `Rules()`), and the command `seal-conformance` (`--key-socket K --store-socket S` hosts the block over two drivers and runs the kit in-process; `--socket P` runs it against a block that another host serves; `--print-declaration`) |

```go
keys := keyv1alpha1connect.NewKeyStoreServiceClient(keyHC, "http://key", call.ClientOptions()...)       // key/awskms, key/software, a card
items := storev1alpha1connect.NewItemServiceClient(storeHC, "http://store", call.ClientOptions()...)    // store/dynamodb, store/memory, ...
b, err := seal.New(ctx, seal.Options{
    Keys: keys, Items: items, Installation: "site-1",
    Purposes: []seal.Purpose{{Name: "session", Use: seal.UseSeal, Code: 1}, {Name: "session-id", Use: seal.UseMac}},
    Rules:    myRules, // who may do what: the host's
    Wraps:    seal.WrapsProven, // required: WrapsFirstForm while an installation moves to proven wraps
})
hc, stop := socket.InProcess(b.Handler())
defer stop()
client := sealv1alpha1connect.NewSealServiceClient(hc, "http://seal", call.ClientOptions()...)
```

`SignWrapped` signs with a signing pair that its minter made under the key port's root layer and the caller keeps as a blob ([record 0050](../../docs/decisions/0050-working-keys-are-wrapped-and-the-token-blocks-ring-mints-its-own-generations.md)): the host declares a `seal.UseSignWrapped` purpose with the class `seal.ClassWorking` (an anchor purpose is refused at the start, [record 0049](../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)), the block checks that the generation is inside its window (the purpose's `Interval` and `Overlap`), asks the host's rules on every call, and only then opens the blob through the root, checks the key against the kid, signs and verifies its own signature. See [Signing with a wrapped pair](docs/seal-block.md#signing-with-a-wrapped-pair).

A wrap of a data key says who made it (`Options.Wraps: seal.WrapsProven`), so a wrap that somebody made without a trusted wrapping key is not used ([what a writer of the store can still do](docs/seal-block.md#what-a-writer-of-the-store-can-still-do)); `seal.WrapsFirstForm` is the form of earlier releases, for the time of the move ([Moving to proven wraps](docs/seal-block.md#moving-to-proven-wraps)). `Options.Wraps` is required.

A host may instead keep each data key as a blob under a root (`Options.DataKeys: seal.DataKeysUnderRoot`, [record 0099](../../docs/decisions/0099-data-keys-under-the-root.md)): no wrapping key and no key agreement, and the root is all the key store has to offer. It sets no `Wraps` and declares `seal.KeyPurposesUnderRoot`. Data sealed under wrapped keys does not open afterwards, and a lost root loses everything: see [Data keys under the root](docs/seal-block.md#data-keys-under-the-root) before choosing it.

`just conformance` runs the kit over the memory drivers of the two ports, `key/software` and `store/memory`, through their sockets (`tools/scripts/conformance-seal.sh`), with proven wraps, once with the first form and once with the data keys under the root; the block's own tests run it over in-memory stand-ins and test what the kit cannot (several recipients, the cache, a port that does not answer).

Dependencies: the ports `key` (its root layer too, for a wrapped purpose) and `store`, `common`, `socket` (the in-memory transport of the command and the tests), the ConnectRPC and Protobuf runtimes, and `github.com/go-jose/go-jose/v4` for AES key wrap (RFC 3394), as sluis key@ had it.
