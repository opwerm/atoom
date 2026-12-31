# embed/openai

The driver of the [embed port](../docs/embed-port.md) for a model server with the OpenAI shape, such as the llama.cpp server, at home ([record 0078](../../docs/decisions/0078-embed-and-rerank-are-two-ports.md)). The library is `atoom.id/embed/openai`, the program `atoom-embed-openai`.

It asks one server. The texts and pictures go to the address of its settings and nowhere else: no redirect is followed and no proxy is taken from the environment. No text, no picture, no vector and no message of the server is logged or put into an error.

```sh
llama-server -m bge-m3-q8_0.gguf --embeddings -np 8 --kv-unified -c 8192 -b 1536 -ub 1536 -t 8 \
  --host 127.0.0.1 --port 8081

atoom-embed-openai --socket /run/atoom/embed --address http://127.0.0.1:8081 --model bge-m3 --model-version q8_0 \
  --engine-name llama.cpp --engine-version b13721 --service local --reach machine --text-tokens 1536
```

## The model server

- `-b` and `-ub` are **at least the largest text in tokens, and the same**. BGE-M3 reads up to 8,192 tokens.
- The pooling comes from the model file (`cls` for BGE-M3, `mean` for EmbeddingGemma 2). Do not set `--pooling`: a wrong one gives vectors that look fine, and only the check finds it.
- Leave the normalising as it is (L2). The driver makes every vector of length 1 anyway.
- Do not switch on the logging of inputs.
- **The licence of the model is between you and its maker**; atoom ships no model. EmbeddingGemma 2 has the licence Apache 2.0, and its page also asks every user to follow Google's [prohibited use policy](https://ai.google.dev/gemma/prohibited_use_policy).

## Pictures

Off unless you set `--pictures llama.cpp`. The driver then takes a picture into the space of the texts ([the port](../docs/embed-port.md#pictures), [record 0088](../../docs/decisions/0088-a-picture-is-an-input-of-embed.md)). The OpenAI shape has no picture for embeddings, so the driver asks llama.cpp in its own form: `GET /props` and `POST /embeddings`, at the root of the server.

```sh
llama-server -m embeddinggemma-2-Q8_0.gguf --mmproj mmproj-embeddinggemma-2-Q8_0.gguf --embeddings \
  --image-min-tokens 280 --image-max-tokens 280 -c 4096 -b 2048 -ub 2048 -np 1 --host 127.0.0.1 --port 8081

atoom-embed-openai --socket /run/atoom/embed --address http://127.0.0.1:8081 --model embeddinggemma-2 --model-version q8_0 \
  --engine-name llama.cpp --engine-version b13721 --service local --reach machine --card embeddinggemma-2 \
  --pictures llama.cpp --picture-tokens 280
```

- `--picture-tokens` is required: what you started the server with. The driver cannot see it. It is part of the `build`, and so is `--send-pixels-side`.
- `-ub` is at least the tokens of a picture.
- Before the first picture the driver asks `/props`. A server that reads no pictures (no `--mmproj`) is `denied` for pictures.
- `/props` names a marker, the text that stands for a picture. It is new at each start of the server. The driver reads it again after a failure, and sends the picture once more only if the marker changed.
- A picture the server cannot take is refused `killed` in its item, only after the server still gave the vector of the text "a". Else the call fails.
- The server counts no tokens of a picture: `usage` has none.

## The card of a model

A card says what makes the space of a model: name, revision, pooling, dimensions, the normalising (`l2`), the prefix of a question and of a document. It also holds the fixed texts the server is checked with, their vectors from the model's reference library, and the least similarity. The driver has the card **`bge-m3`** (BAAI/bge-m3, `cls`, 1,024 numbers, no prefixes, similarity 0.99, four texts), and it is the default. **`embeddinggemma-2`** (google/embeddinggemma-2, `mean`, 768 numbers, a prefix for a question and one for a document, similarity 0.997, five texts) is the other: `--card embeddinggemma-2`. Vectors of the two cannot be compared, so a host that changes the model embeds everything again. `--card-file` replaces both:

```json
{
  "name": "BAAI/bge-m3", "revision": "5617a9f61b028005a4858fdac845db406aefb181", "pooling": "cls",
  "dimensions": 1024, "normalising": "l2", "question_prefix": "", "document_prefix": "", "similarity": 0.99,
  "reference": [{"name": "code", "text": "...", "vector": "<base64 of the float32 values, little endian>"}]
}
```

The file is read at start, is at most 4 MiB and is read strictly: a member twice, or a name that is not exactly one of these (the case counts), is refused. `similarity` is optional (0.99), above 0 and below 1: the cosine of a vector with itself comes out a little under 1. With no `reference` the space stays `unchecked`, and only a wrong number of dimensions is found.

A card may also hold reference pictures, for a driver with `--pictures`:

```json
"pictures": [{"name": "cup", "media_type": "image/png", "data": "<base64 of the file>", "vector": "<as above>"}],
"picture_similarity": 0.99
```

A picture is sent as the card has it, so keep it small: the whole card is at most 4 MiB. `picture_similarity` is optional (0.99). The card `embeddinggemma-2` has two, both drawn for it (a house, an invoice), with 0.98. `bge-m3` reads no pictures. The driver sends them with each check, so with `--check-every` 10 minutes a server without a GPU spends about 10 seconds on them each time it is in use.

## The check

The driver embeds the texts of the card and compares each with its vector: the cosine of every one is at least the similarity of the card. It checks before the first call, after anything that may mean another server now answers, and when the last pass is older than `--check-every`; with `--check-ahead` it renews the pass before that ([checking ahead](../docs/embed-port.md#checking-ahead)). After a failed check every call is `denied` until a check passes. [More](../docs/embed-port.md#spaces).

## Long texts and tokens

A text over `--text-bytes` is `bound` in its item. With `--text-tokens` the driver asks the server to count each text (`/tokenize`, the marks of the model included, which is what the server counts for an embedding) and refuses a longer one `bound`: one more request for each text. A count that fails refuses the text only if the text "a" can still be counted. A server with no `/tokenize` is `denied`. Without the flag the server's own refusal of a text over its batch is read as `bound` too (the fixed message of llama.cpp). Nothing is cut.

## The space and the build

The space of BGE-M3 is `emb1-422cca3c22f51157` and the one of EmbeddingGemma 2 is `emb1-f40c088f5d35eab6`, in every release. `--model-version`, `--engine-version`, `--engine-name`, `--model` and `--server-batch` change the `build`, never the space.

## When the server fails

| The server | What the host gets |
| --- | --- |
| is not reached, is loading, or answers 502, 503 or 504 | the call is `engine` |
| answers 401, 403, 404 or 501, or the token file cannot be read | the call is `denied` |
| answers 429 | the call is `quota` |
| answers 408, or takes longer than `--wall` | the call is `slow` |
| answers 413, or says a text is too long | that text is `bound` in its item |
| answers 500 or another status, breaks the connection, or gives an answer that is none | `killed`: the texts are sent one at a time, and the bad one is refused in its item if "a" still works; else the call |

When the texts of the check are the ones refused `bound`, the check fails and the call is `denied`. [What a host does](../docs/embed-port.md#outcomes-of-a-call).

## Settings

| Flag | Default | What it is |
| --- | --- | --- |
| `--address` | required | `http://host:port`, `https://...` or `unix:/path` |
| `--reach` | required | `machine` (a Unix socket or loopback only), `network` or `hosted` |
| `--allow-plain-http` | off | http without TLS to an address that is not loopback |
| `--model`, `--model-version` | required, none | the model the server is asked for, and the version of its file |
| `--engine-name`, `--engine-version` | `openai-compatible`, required | the serving program |
| `--service` | required | where the model runs, as every answer says |
| `--region` | none | for `hosted`: a region that may process the texts (repeatable) |
| `--token-file` | none | a bearer token, read at each call |
| `--card`, `--card-file` | `bge-m3`, none | the card of the model: `bge-m3`, `embeddinggemma-2` or a file |
| `--server-batch` | 4 | texts in one request to the server |
| `--texts` | 64 | texts in one call |
| `--text-bytes` | 32 KiB | bytes of one text |
| `--text-tokens` | 0 | tokens of one text; 0 counts none |
| `--call-bytes` | 1 MiB | bytes of the texts of one call, at most 3 MiB |
| `--wall` | 5 min | the longest one call may take |
| `--concurrency`, `--question-concurrency` | 1, 2 | calls with documents and with questions at once |
| `--check-every` | 10 min | how long a passed check is good |
| `--check-ahead` | off | renew a passed check of the texts before it runs out, so that a call does not wait for it while a pass is good; it sends requests while nobody calls ([checking ahead](../docs/embed-port.md#checking-ahead)) |
| `--pictures` | none | take pictures too; the only value is `llama.cpp` |
| `--picture-tokens` | none | required with `--pictures`: the tokens the server gives a picture |
| `--picture-bytes` | 32 MiB | bytes of one picture |
| `--picture-pixels` | 52,000,000 | width times height of one picture |
| `--send-pixels-side` | 1,024 | the longer side a picture is shrunk to before it is sent |
| `--price-currency`, `--price-input-micros`, `--price-output-micros` | none | the price, per million tokens |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory, so that every extension of the function can read it ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`) are those of [the socket guard](../../docs/socket-guard.md).

## Telemetry

The thin main (`cmd/openai`) writes its log to stderr. **Nothing leaves the machine unless an address is set** in the standard variables of OpenTelemetry, such as `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318`. With one, the log is also sent, with the count and duration of the calls of the port; `OTEL_TRACES_EXPORTER=otlp` adds a span for each call. No text, vector or name of a file is sent ([what is sent](../../otel/README.md)). The library itself has no telemetry and requires none: it logs through its logger and reports its calls to the [hook of the ports](../../common/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, on a listener of its own. It checks no caller: a TCP address other than loopback shows the metrics to the network, and an empty host means every interface. A UNIX socket has mode 0600 |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

Measured on 2026-12-29, Linux amd64, Go 1.27.5, the release flags, against a stand-in of the model server on loopback; resident memory, median of three runs, at rest and after 200 calls of one short text:

| The program | At rest | After 200 calls |
| --- | --- | --- |
| before it had telemetry | 10.0 MiB | 16.1 MiB |
| no address | 14.6 MiB | 20.5 MiB |
| `--metrics` alone | 15.2 MiB | 20.8 MiB |
| an address: logs and metrics | 18.7 MiB | 24.4 MiB |
| an address, traces on | 18.5 MiB | 25.2 MiB |

The executable grew from 10.0 to 14.4 MiB.

## Measured

2026-12-26, **x86-64 CPU only**, llama.cpp b13721, 8 threads, on a machine that was busy with other work, so the times are rough.

| What | Result |
| --- | --- |
| cosine to the reference vectors | Q8_0 0.9988 to 0.9996, F16 0.99999 or more: both `checked` |
| Q8_0 with `--pooling mean`; a Korean fine-tune of BGE-M3 | `failed`, every call `denied` |
| the conformance kit with Q8_0, with and without `--text-tokens` | all cases that apply pass |
| two long texts that differ in the last word | cosine at most 0.9998 (10 to 6,000 words); the same text twice gives the same numbers |
| tokens counted against the server's usage (five texts, up to 1,202 tokens) | equal |
| one question, nothing else at work | 25 ms |
| one question while 64 documents (19,550 tokens) are embedded, `--server-batch` 4 | median 0.8 s, at most 1.2 s; the documents took 24 s |
| the same, `--server-batch` 1 | median 0.2 s, at most 1.8 s; the documents took 30 s |
| the same, `--server-batch` 64 | the question waited for all the documents, 24 s |

From the measurement of the threshold on the same day: Q4_K_M (0.968 to 0.984) and Q2_K fail the check of this card.

2026-12-27, **EmbeddingGemma 2**, the same kind of machine, its card and `--text-tokens 1536`:

| What | Result |
| --- | --- |
| cosine to the reference vectors | Q8_0 0.9993 to 0.9999, BF16 0.99999 or more: `checked` |
| Q4_K_M (0.985 to 0.995), Q4_0, Q2_K; Q8_0 with `--pooling cls` or `last` | below 0.997; Q4_K_M and `cls` were tried with the driver: `failed`, every call `denied` |
| the conformance kit with Q8_0 | all cases that apply pass (12; 2 do not apply) |

2026-12-27, **the model server on the GPU of an NVIDIA Jetson Orin**, llama.cpp build 13681, Q8_0, the flags above with `-ngl 99` and without the prompt cache. The driver ran on another machine, x86-64, and reached the server over a network: about 8 ms of each time below is the way there and back.

| What | Result |
| --- | --- |
| cosine to the reference vectors | 0.9987 to 0.9995: `checked`, the first call with the check 0.18 s |
| the same with `--pooling mean` | `failed`, the call `denied` |
| the conformance kit, with and without `--text-tokens` | all cases that apply pass (12; 2 do not apply) |
| tokens counted against the server's usage (five texts, up to 1,068 tokens) | equal |
| `--text-tokens 1536`: texts of 257, 1,536, 1,538 and 246 tokens in one call | the third is `bound`, the others have their vectors |

One question, alone and while 64 documents (13,523 tokens, so not the documents of the table above) are embedded; three rounds each:

| `--server-batch` | the question alone | beside the documents | at most | the documents |
| --- | --- | --- | --- | --- |
| 1 | 34 ms | median 0.07 s | 0.15 s | 5.4 to 5.5 s |
| **4**, the default | 38 ms | median 0.23 s | 0.33 s | 4.4 to 4.5 s |
| 64 | 38 ms | median 2.2 s, of 6 questions only | 4.3 s | 4.6 s |

A larger batch than the default gains nothing here, and questions wait longer.

2026-12-28, **pictures**: x86-64 CPU only, llama.cpp b13721, 4 threads, a busy machine. EmbeddingGemma 2 Q8_0 with its `mmproj` Q8_0, 280 tokens for a picture, `--send-pixels-side` 1024.

| What | Result |
| --- | --- |
| one picture | 4.3 to 4.6 s; 6.3 s for a JPEG of 10,109 by 4,542 pixels, which is decoded and shrunk first |
| nine public pictures, a question for each | the right picture is first for 9 of 9; twice by a small margin (0.719 against 0.707, 0.741 against 0.723) |
| the same picture twice | cosine 1.000000 |
| the conformance kit | all cases that apply pass |
| the two reference pictures of the card, against the model's reference library | 0.9992 and 0.9967; the same with BF16 files |
| the same with 140 tokens for a picture; without the token flags | at least 0.987; at least 0.983: `checked` |
| the same with 70 tokens; with `--pooling cls` or `last` | 0.943; at most 0.74: `failed` |
| the server started without `--mmproj` | every picture `denied`, within 2 s; texts work |

**Not measured:** pictures on a GPU or on ARM, the driver itself on ARM, vLLM or another server, texts near 8,192 tokens against the reference, other work on the same GPU, a run of many hours, the quality of the search.
