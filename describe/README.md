# describe

The describe port: a picture goes in, a description of it for search comes out ([record 0071](../docs/decisions/0071-ai-is-a-port-for-each-task.md)). As a ConnectRPC contract (`atoom.describe.v1alpha1.DescribeService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/describe` | the port: the proto, the Go stubs (`gen/`), `Send`, `Classify` and `AttemptOf` for a host; `NewHandler`, `Start`, `Refusal` and `Call` for a driver |
| `atoom.id/describe/conformance` | [the conformance kit](conformance/README.md), with `describe-conformance`, and a driver for tests only (`plain`) |
| `atoom.id/describe/openai` | [the driver for a model server with the OpenAI shape](openai/README.md): the library and its program `atoom-describe-openai` |

The one driver for real pictures is [`describe/openai`](openai/README.md). The rules are in [the port page](docs/describe-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
