# notify

The notify port: a short notice of a configured sentence goes to a configured destination ([record 0073](../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md)). As a ConnectRPC contract (`atoom.notify.v1alpha1.NotifyService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/notify` | the port: the proto, the Go stubs (`gen/`), `Send` and `Classify` for a host, the `Service` over a `Driver` |
| `atoom.id/notify/conformance` | [the conformance kit](conformance/README.md), with `notify-conformance`, and a driver for tests only (`plain`) |
| `atoom.id/notify/mail` | [the mail driver](mail/README.md): the library and its program `atoom-notify-mail` |
| `atoom.id/notify/telegram` | [the Telegram bot driver](telegram/README.md): the library and its program `atoom-notify-telegram` |

The drivers are mail and a Telegram bot. The rules are in [the port page](docs/notify-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
