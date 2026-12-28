# search

The search port: full-text search over documents that change, with fields, filters and counts, under the host's declaration ([record 0067](../docs/decisions/0067-search-is-a-port-of-its-own-beside-index.md)). A **write side** takes changes of documents together with the feeder's next cursor in one transaction; a **read side** finds documents, counts them, and marks words in a text. As a ConnectRPC contract (`atoom.search.v1alpha1`: `SearchWriteService`, `SearchReadService`), its Go stubs, its documentation, and a conformance kit.

| Module | What it is |
| --- | --- |
| `atoom.id/search` | the port: the proto, the Go stubs (`gen/`), the checks of a declaration and of a request, and `Fuse`, which joins two lists of hits by place |
| `atoom.id/search/words` | [the words library](words/README.md): splitting, folding, languages, base forms; 23 languages |
| `atoom.id/search/engine` | [the engine](engine/README.md) of the drivers: the one place that writes SQL |
| `atoom.id/search/conformance` | [the conformance kit](conformance/README.md), with `search-conformance` |
| `atoom.id/search/sqlite` | [the SQLite driver](sqlite/README.md) |
| `atoom.id/search/postgres` | [the PostgreSQL driver](postgres/README.md) |

A driver may also keep vectors and find the nearest ones under the same grant and filters ([vectors](docs/search-port.md#vectors), PostgreSQL with pgvector only). The rules, the words of a query, the limits and the refusals are in [the port page](docs/search-port.md). There is no Rust stub crate yet: a consumer in Rust generates its client from the proto.

The search holds every word of the texts in clear: read the first lines of the port page before you point it at anything private.

Status: v1alpha1. A field may change until the contract becomes v1beta1; a breaking change raises the minor version of the repository.
