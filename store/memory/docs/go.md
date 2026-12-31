# The memory driver in Go

The same driver as the Rust one ([what it does](memory.md)), for a Go host. It runs inside the host's own process, so it works where no second process can run beside the host: in a unit test, in one program on one machine, and in an AWS Lambda function.

```go
s, err := memory.New(memory.Options{})
if err != nil { ... }
go s.RunSweeper(ctx)
client, stop := socket.InProcess(s.Handler())
defer stop()
items := storev1alpha1connect.NewItemServiceClient(client, "http://store", call.ClientOptions()...)
```

- **By name.** `memory.Entry()` is its entry for the registry of [`driver`](../../../driver/README.md): `store-memory`, in process, with its sweeper. Each `Open` makes a store of its own. The settings are `sweepInterval` and `retention` (durations as text, `"30s"`) and `allowRestore`; an unknown one is refused.
- **It is `lossy`.** A host that requires `strict` is refused at start. On AWS Lambda every instance of a function has a store of its own, and loses it when the instance ends. Two instances never see the same items, so nothing that must be shared or kept may live in it there.
- **The sweeper.** A read never shows an expired item, with or without `RunSweeper`. Without it nothing frees the memory of expired items and the change log grows without end. On AWS Lambda a function stands still between two calls, and so does its timer: the memory is freed at the next call that lasts long enough for a tick, or when the host calls `Sweep()`.
- **Memory.** Everything is in the memory of the host, and nothing bounds how much: `Export` copies the items before it sends them.
- **The clock.** `Options.Clock` is the time by which an item ends and the change log is trimmed; nil is the real clock. A test of a host sets it to move time on without waiting. The store calls it with its lock held, so it must not call the store, and `RunSweeper` still ticks by the real clock. The Rust crate has no such setting.
- **What a test can use.** `Reset()` makes an empty store whose log has a new epoch, so a saved position is refused. `Sweep()` writes the delete rows of expired items at a moment that the test chooses.

`cmd/memory` serves the driver on a socket for the conformance kit. It is not released: the program `atoom-store-memory` is the Rust one.
