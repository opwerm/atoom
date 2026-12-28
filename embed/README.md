# embed

The embed port: texts go in, a vector for each comes out, for a search by meaning ([record 0078](../docs/decisions/0078-embed-and-rerank-are-two-ports.md)). A driver may also take a picture into the same space ([record 0088](../docs/decisions/0088-a-picture-is-an-input-of-embed.md)). As a ConnectRPC contract (`atoom.embed.v1alpha1.EmbedService`), its Go stubs, the Go library a driver sits on, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/embed` | the port: the proto, the Go stubs (`gen/`), `Classify` and `AttemptOf` for a host; `New`, `Backend` and `SpaceName` for a driver |
| `atoom.id/embed/conformance` | [the conformance kit](conformance/README.md), with `embed-conformance`, and a driver for tests only (`plain`) |
| `atoom.id/embed/openai` | [the driver for a model server with the OpenAI shape](openai/README.md): the library and its program `atoom-embed-openai` |

The one driver for real vectors is [`embed/openai`](openai/README.md). The rules are in [the port page](docs/embed-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
