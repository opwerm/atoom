# convert

The convert port: a document goes in, its text comes out by page ([record 0068](../docs/decisions/0068-convert-is-a-port.md)). Recordings are [the transcribe port](../transcribe/README.md) ([record 0074](../docs/decisions/0074-voice-is-a-port-of-its-own.md)). As a ConnectRPC contract (`atoom.convert.v1alpha1.ConvertService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/convert` | the port: the proto, the Go stubs (`gen/`), `Send` and `Classify` for a host, `Gate`, `Clean` and `Cut` for a driver |
| `atoom.id/convert/conformance` | [the conformance kit](conformance/README.md), with `convert-conformance`, and two drivers for tests only (`plain`, and `drawn`, which draws pages) |
| `atoom.id/convert/pdf` | [the PDF driver](pdf/README.md): the library and its program `atoom-convert-pdf` |
| `atoom.id/convert/scan-openai` | [the driver for pictures of text](scan-openai/README.md), with a vision model: the library and `atoom-convert-scan-openai` |
| `atoom.id/convert/scan-blocks` | [the driver that reads a picture block by block](scan-blocks/README.md), with a layout server and a vision model: the library and `atoom-convert-scan-blocks` |
| `atoom.id/convert/office` | [the Office driver](office/README.md), docx, xlsx, pptx and OpenDocument: the library and `atoom-convert-office` |
| `atoom.id/convert/confine` | [the walls of a child process](confine/README.md), shared by the drivers that read hostile files; no port |

The drivers for real files are [`convert/pdf`](pdf/README.md), PDF with PDFium, [`convert/office`](office/README.md), Office files with a reader of our own, [`convert/scan-openai`](scan-openai/README.md), pictures with a vision model, and [`convert/scan-blocks`](scan-blocks/README.md), pictures block by block. All are in Go. The rules are in [the port page](docs/convert-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
