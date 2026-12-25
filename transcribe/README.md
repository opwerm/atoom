# transcribe

The transcribe port: a recording goes in, what is said in it comes out, by time and in one language ([record 0074](../docs/decisions/0074-voice-is-a-port-of-its-own.md)). As a ConnectRPC contract (`atoom.transcribe.v1alpha1.TranscribeService`), its Go stubs, what a host and a driver share, its documentation and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/transcribe` | the port: the proto, the Go stubs (`gen/`), `Send` and `Classify` for a host, `Gate` and `Cut` for a driver |
| `atoom.id/transcribe/conformance` | [the conformance kit](conformance/README.md), with `transcribe-conformance`, and a driver for tests only (`plain`) |
| `atoom.id/transcribe/openai` | [the driver](openai/README.md) with a Whisper server: the library and its program `atoom-transcribe-openai` |

All are in Go. The rules are in [the port page](docs/transcribe-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto. Documents, such as PDF and pictures of pages, are [the convert port](../convert/README.md).

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
