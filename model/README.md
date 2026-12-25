# model

The model port: instructions, text and pictures go in; text, or JSON that fits a schema, comes out ([record 0069](../docs/decisions/0069-a-language-or-vision-model-is-a-port.md)). One call is one question to one model. As a ConnectRPC contract (`atoom.model.v1alpha1.ModelService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/model` | the port: the proto, the Go stubs (`gen/`); `NewRequest`, `Send`, `Classify` and `AttemptOf` for a host; `Gate`, `ParseSchema`, `Answer`, `Refuse`, `SetCost` and `Clean` for a driver; the package `picture` |
| `atoom.id/model/conformance` | [the conformance kit](conformance/README.md), with `model-conformance`, a stand-in for the service and a driver for tests only (`plain`) |
| `atoom.id/model/openai` | [the driver for the OpenAI shape](openai/README.md) (llama.cpp, vLLM): the library and its program `atoom-model-openai` |

The rules are in [the port page](docs/model-port.md). A driver for Bedrock is planned and not built. There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
