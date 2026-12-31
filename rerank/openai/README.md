# rerank/openai

The driver of the [rerank port](../docs/rerank-port.md) for a model server with the shape of llama.cpp and vLLM (`POST /v1/rerank`), at home ([record 0078](../../docs/decisions/0078-embed-and-rerank-are-two-ports.md)). OpenAI itself has no such call: the name says the family of servers. The library is `atoom.id/rerank/openai`, the program `atoom-rerank-openai`.

It asks one server. The texts go to the address of its settings and nowhere else: no redirect is followed and no proxy is taken from the environment. No text and no message of the server is logged or put into an error.

```sh
llama-server -m bge-reranker-v2-m3-Q8_0.gguf --reranking -c 8192 -b 2048 -ub 2048 --host 127.0.0.1 --port 8082

atoom-rerank-openai --socket /run/atoom/rerank --address http://127.0.0.1:8082 --model bge-reranker-v2-m3 --model-version q8_0 \
  --engine-name llama.cpp --engine-version b13709 --service local --reach machine
```

## The model server

- `--reranking`: a server started without it does not re-rank, and every call is `denied`. **With it and a model that embeds, llama.cpp starts and answers with scores that mean nothing**: the check finds that, and every call is `denied` too.
- `--ubatch-size` (`-ub`) **holds the longest pair in tokens**, a question with one candidate. **512, the default, is too small**: a part of a few hundred tokens with a question passes it easily in some languages. Set `-b` to the same.
- A re-ranker and an embedding model are two servers: one process of llama.cpp does one of the two.
- Do not switch on the logging of inputs.
- **The licence of the model is between you and its maker**; atoom ships no model.

## The check

The driver carries four very plain questions with the same four texts, and asks the server for the scores of all four with each question. Each text answers one of the questions, and must score higher there than the other three. Scores that mean nothing pass once in 256 times; a server that prefers a text or a place never does. The driver checks before the first call, after anything that may mean another server now answers, and when the last pass is older than `--check-every`; with `--check-ahead` it renews the pass before that ([checking ahead](../docs/rerank-port.md#checking-ahead)). After a failed check every call is `denied` until a check passes. Each check is 16 short pairs, four requests with the default `--server-batch`. [More](../docs/rerank-port.md#the-score-check).

## Long texts

A pair over `--pair-bytes` is `bound` in its place. **The driver cannot count tokens** (`pair_tokens` is 0): the server's own refusal of a pair over its batch is read as `bound` too (the fixed message of llama.cpp). Set `--pair-bytes` so that a pair fits the batch of the server. A server that cuts long texts must have the cutting off. Nothing is cut by the driver.

## The build

`build` changes with `--model`, `--model-version`, `--engine-name`, `--engine-version`, `--server-batch` and the driver's own rules.

## When the server fails

| The server | What the host gets |
| --- | --- |
| is not reached, is loading, or answers 502, 503 or 504 | the call is `engine` |
| answers 401, 403, 404 or 501, or the token file cannot be read | the call is `denied` |
| answers 429 | the call is `quota` |
| answers 408, or takes longer than `--wall` | the call is `slow` |
| answers 413, or says a pair is too long | that candidate is `bound` in its place; the call, if the question with "a" is too long too |
| answers 500 or another status, breaks the connection, or gives an answer that is none | `killed`: the candidates are sent one at a time, and the bad one is refused in its place if "a" still works; else the call |

When the texts of the check are the ones refused, the check fails and the call is `denied`. [What a host does](../docs/rerank-port.md#outcomes-of-a-call).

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
| `--server-batch` | 4 | candidates in one request to the server |
| `--candidates` | 50 | candidates in one call |
| `--question-bytes` | 8 KiB | bytes of the question |
| `--pair-bytes` | 32 KiB | bytes of the question with one candidate |
| `--call-bytes` | 1 MiB | bytes of the texts of one call, at most 3 MiB |
| `--wall` | 5 min | the longest one call may take |
| `--concurrency` | 2 | calls at once |
| `--check-every` | 10 min | how long a passed check is good |
| `--check-ahead` | off | renew a passed check before it runs out, so that a call does not wait for it while a pass is good; it sends requests while nobody calls ([checking ahead](../docs/rerank-port.md#checking-ahead)) |
| `--price-currency`, `--price-input-micros`, `--price-output-micros` | none | the price, per million tokens |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory, so that every extension of the function can read it ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`) are those of [the socket guard](../../docs/socket-guard.md).

## Tried

2026-12-28, **x86-64 CPU only**, llama.cpp b13709 with the command above, bge-reranker-v2-m3 in Q8_0, 8 threads, on a machine that was busy with other work, so the times are rough.

- The [kit](../conformance/README.md) passes. The two cases that do not apply are skipped: the reach is the machine, and the check does not fail.
- The four questions of the check pass by a wide margin. With the embedding model bge-m3 in the place of the re-ranker the check fails, and every call is `denied`.
- A Dutch question puts the Dutch, the English and the Russian text that answer it above the others.
- A pair over the 2,048 tokens of the batch is a 400 with a fixed message, `bound` in its place, and the others are scored. While the model loads the server answers 503, which is `engine`; the next call after that checks and is answered.
- The score of a pair moves a little with what stands beside it in a request: up to 0.02 where the scores of an answer lie 15 apart.

| Candidates | Tokens of a pair | Time of a call |
| --- | --- | --- |
| 20 | 50 | 1.8 s |
| 50 | 50 | 4.1 s |
| 20 | 260 | 8.3 s |

So on a CPU a host sends few and short candidates. **Not measured:** a GPU, ARM, vLLM or another server, and the quality of the order on real questions.
