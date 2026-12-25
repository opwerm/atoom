# store/export

What both sides of an [`Export`](../docs/store-port.md#export) of the store port share: the digest that the last message carries, and the check a caller makes of a stream before it takes it.

| | |
|---|---|
| Rust crate | `atoom-store-export`: `Digest`, `Check`, `Broken`, `Summary` |
| Go package | `atoom.id/store/export`, in the module of the port |

It is not part of the crate `atoom-store`, because a port requires only the ConnectRPC and Protobuf runtimes and this needs a hash library. It is listed as a shared library (`tools/isolation/shared.txt`): every driver and kit of the port may require it, and so may a block.
