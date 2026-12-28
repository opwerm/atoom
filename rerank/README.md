# rerank

The rerank port: a question and candidate texts go in, a score for each candidate comes out, to order the hits of a search ([record 0078](../docs/decisions/0078-embed-and-rerank-are-two-ports.md)). As a ConnectRPC contract (`atoom.rerank.v1alpha1.RerankService`), its Go stubs, the Go library a driver sits on, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/rerank` | the port: the proto, the Go stubs (`gen/`), `Classify` and `AttemptOf` for a host; `New` and `Backend` for a driver |
| `atoom.id/rerank/conformance` | [the conformance kit](conformance/README.md), with `rerank-conformance`, and a driver for tests only (`plain`) |
| `atoom.id/rerank/openai` | [the driver for a model server with the shape of llama.cpp and vLLM](openai/README.md): the library and its program `atoom-rerank-openai` |

The one driver for real scores is [`rerank/openai`](openai/README.md). The rules are in [the port page](docs/rerank-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
