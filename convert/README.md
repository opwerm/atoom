# convert

The convert port: a file goes in, its text comes out ([record 0068](../docs/decisions/0068-convert-is-a-port.md)). As a ConnectRPC contract (`atoom.convert.v1alpha1.ConvertService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/convert` | the port: the proto, the Go stubs (`gen/`), `Send` and `Classify` for a host, `Gate`, `Clean` and `Cut` for a driver |
| `atoom.id/convert/conformance` | [the conformance kit](conformance/README.md), with `convert-conformance`, and a driver for tests only (`plain`) |
| `atoom.id/convert/pdf` | [the PDF driver](pdf/README.md): the library and its program `atoom-convert-pdf` |

The one driver for real files is [`convert/pdf`](pdf/README.md): PDF, with PDFium, in Go. The rules are in [the port page](docs/convert-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
