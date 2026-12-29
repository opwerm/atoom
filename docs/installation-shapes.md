# Installation shapes: what is tested in each

Every part of atoom is offered in every installation shape, with the same behaviour ([record 0085](decisions/0085-one-program-for-every-installation-shape.md)). The [table of packages](packages.md) says which file each program has for each shape, and why one is missing. This page says what is **tested**.

## The test

`just conformance-shapes` takes one small program made of atoom's parts ([`tools/interop/example`](../tools/interop/example)): the `seal` and `token` blocks over a store and a key driver. The **same executable** runs in every shape. Only its configuration file differs, which names the drivers. CI runs it on Linux, amd64 and arm64.

In each shape every instance works at the same time. The first notes are sealed at different instances, which must agree on one data key. A token signed at one instance is checked at another. A counter that lets three calls through lets exactly three through. Then a part of the installation is killed without warning, and everything that was acknowledged has to be there.

| Shape | What runs | What is killed | Memory of the program |
| --- | --- | --- | --- |
| One program alone | the program, with `store/memory` and `key/software` in its process | a new start: the keys are there, the notes are not, and the program refuses this store unless its configuration accepts the loss | 34 MiB |
| One machine | the program, `store/rqlite` behind a socket (15 MiB), rqlite (41 MiB) | all three | 30 MiB |
| Three boards | the same three on each board, one rqlite cluster | each board in turn; the other two go on, and it comes back | 30 MiB |
| Containers | two containers with a read-only root, no capabilities, an ordinary user and a limit of 64 MiB, on PostgreSQL with `store/postgres` in the process | each container in turn, then PostgreSQL | 36 MiB |
| AWS Lambda | the program as a function in two execution environments, with `store/dynamodb` and `key/awskms` in its process | one environment | 35 MiB |

The memory is the resident memory after the work above, on Linux amd64 on 2026-12-27. It says how large a small installation is, not what a busy one needs.

The instances of one installation have the same software keys: a copy of the key directory each. Boards with a key of their own each use `Recipients` of the [`seal` block](../blocks/seal/README.md) instead, which this test does not.

`just conformance-lambda` does the other half of Lambda: it starts every released extension but `transport/nats` as Lambda starts it.

**An image of your own** needs root certificates when the program calls AWS or any other address over TLS. An image made `FROM scratch` has none, and the program then stops with `certificate signed by unknown authority`. The images that atoom releases have them.

## Telemetry

A program sends nothing until an address is set ([`otel`](../otel/README.md)). The thin mains of the drivers have it, in Go and in Rust ([`blob/fs`](../blob/fs/README.md#telemetry), for one); nothing under `key/`, `blocks/` or `programs/` does. [`embed/openai`](../embed/openai/README.md#telemetry) says at length what is sent. The test of each runs the program on one machine against a stand-in of a collector on loopback. The shapes above are not tested with it.

| Shape | Where the telemetry goes |
| --- | --- |
| One machine, boards | a collector on the same machine at `http://127.0.0.1:4318`, or one elsewhere over `https` (`http` only with `--otel-allow-plain-http`). A scraper reads `--metrics` |
| Containers | a collector at its name in the cluster: `https`, or `--otel-allow-plain-http`. A scraper reads `--metrics` on an address of the container, which every process that reaches it may read |
| AWS Lambda | the extension sends to a collector that the function can reach. A frozen environment sends nothing until it runs again, the last batch goes on SHUTDOWN if Lambda gives the time, and nothing reads `--metrics` |

## What is not tested

- **The boards** are three sets of processes on one machine. No network between them is cut or slow.
- **Kubernetes** itself is not there: the containers have the rules of a restricted pod, and no more.
- **AWS** is not there: DynamoDB Local, a fake of KMS, and a stand-in of Lambda's APIs under a filter that refuses what real Lambda refused on 2026-12-27. Its kernel, its limits and its clock are not there. What was tried on real Lambda is in [record 0085](decisions/0085-one-program-for-every-installation-shape.md#seen-on-real-lambda).
- **Cards** have their own runs, on real hardware.
- **Telemetry** in these shapes, as said above.
