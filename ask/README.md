# ask

The ask port: a question of a configured sentence with 2 to 4 fixed answers, and one answer from one listed person ([record 0073](../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md)). As a ConnectRPC contract (`atoom.ask.v1alpha1.AskService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/ask` | the port: the proto, the Go stubs (`gen/`), `Ask`, `Classify` and `Await` for a host, the `Service` over a `Driver` |
| `atoom.id/ask/conformance` | [the conformance kit](conformance/README.md), with `ask-conformance`, and a driver for tests only (`plain`) |

| Driver | What it is |
| --- | --- |
| `atoom.id/ask/telegram` | [the Telegram bot driver](telegram/README.md), with `atoom-ask-telegram` |

The rules are in [the port page](docs/ask-port.md). An answer is not a proof: read [that section](docs/ask-port.md#an-answer-is-not-a-proof) before a host uses one.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
