# convert/scan-openai

The driver of the [convert port](../docs/convert-port.md) that reads the text of a picture, such as a scan, with a vision model on a server with the OpenAI shape (llama.cpp, vLLM). The library is `atoom.id/convert/scan-openai`, the program `atoom-convert-scan-openai`.

A picture (JPEG or PNG) is one page and gives at most one piece. The text is a model's: it can hold words that are not in the picture (`engine.generated`). The driver asks one server, with no retry. The picture goes to the address of its settings and nowhere else: no redirect is followed and no proxy is taken from the environment. No text of an answer or of the picture is logged or put into an error.

```sh
atoom-convert-scan-openai --socket /run/atoom/scan --address http://127.0.0.1:8080 \
  --model qwen --engine-name llama.cpp --engine-version b13709 --service local --reach machine
```

## Instructions

The built-in words are: "Write down all text on this page exactly, keep the reading order and the language, no comments. If there is no text, answer with the single word NONE." Their version is `scan-1`, and every answer says it (`engine.instructions`). `--instructions FILE` replaces them: the whole text of the file, at most 16 KiB, read at start. The version is then `file-sha256:<digest>`. `languages` of the source are not used: the model keeps the language of the page.

## What the host reads

| What happened | The answer |
| --- | --- |
| text | one piece, page 1 |
| no text (the model says `NONE`) | no piece |
| the token limit ended the answer | what came, with `text_cut`; also with no piece |
| the model got stuck and only repeated itself | what came before, with `text_unread` ([below](#a-model-that-repeats-itself)); also with no piece |
| more text than `--text-bytes` | cut, with `text_cut` |
| an empty answer | `killed`: the host may try a limited number of times |
| the model or a filter would not answer | `declined` |
| the server takes no more calls, refuses the credential, or is too slow | `quota`, `denied`, `slow` |
| the server is not reached, is loading, or answers 502, 503 or 504 | `engine` |
| the server fails on it (500 or another status), breaks the connection, or answers what is no answer | `killed` |
| the token file cannot be read or holds no token | `denied` |
| not a picture of the kind said, damaged, over a limit | `kind`, `broken`, `bound` |

A refusal of a call that reached the server has an `Attempt` detail.

## A model that repeats itself

A small model may get stuck on a page and write one thing again and again until its token limit. The driver asks for the answer in pieces and hangs up when the end repeats one unit of at most 400 characters 12 times more and over 800 characters (40 times more when the unit has no letter and no digit). llama.cpp then stops its work. The start is kept, and `text_unread` says that a part is missing ([record 0087](../../docs/decisions/0087-an-answer-that-only-repeats-itself-is-ended.md)).

- **Do not read such a page again with a higher limit.** Another picture of it, such as one half at a time, or another model may help.
- **`usage` is unset after a hang-up:** the server gives its count only at the end. With a hosted service and a money limit, use `--keep-loops`.
- A model that repeats itself in other words each time is not found: it runs to its limit, with `text_cut`.

## Settings

| Flag | Default | What it is |
| --- | --- | --- |
| `--address` | required | `http://host:port`, `https://...` or `unix:/path` |
| `--reach` | required | `machine` (a Unix socket or loopback only), `network` or `hosted` |
| `--allow-plain-http` | off | http without TLS to an address that is not loopback |
| `--model`, `--model-version` | required, none | the model the server is asked for |
| `--engine-name`, `--engine-version` | `openai-compatible`, required | the serving program |
| `--service` | required | where the model runs, as every answer says |
| `--region` | none | for `hosted`: a region that may process the picture (repeatable) |
| `--token-file` | none | a bearer token, read at each call |
| `--thinking`, `--temperature`, `--server-shrinking` | server's, 0, none | as in [describe/openai](../../describe/openai/README.md) |
| `--output-tokens` | 4096 | the most one picture may use, thinking included |
| `--keep-loops` | off | take the answer in one piece and keep one that repeats itself, for a server that cannot answer in pieces |
| `--text-bytes` | 64 KiB, at most 1 MiB | the text that is kept |
| `--picture-bytes`, `--picture-pixels` | 32 MiB, 52,000,000 | one picture as it comes; `input_bytes` is the first |
| `--picture-side` | 2048 | the longer side a picture is shrunk to |
| `--wall` | 10 min | the longest one call may take |
| `--concurrency` | 1 | pictures at once |
| `--price-currency`, `--price-input-micros`, `--price-output-micros` | none | the price, per million tokens |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory, so that every extension of the function can read it ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags are those of [the socket guard](../../docs/socket-guard.md).

## Speed and quality

The llama.cpp server on a processor, with a model of 0.8 B parameters and two generated pages, one Dutch and one Russian: the text came back exact, apart from blank lines. Real scans are harder: a small model can reach its token limit on many of them, which the answer shows as `text_cut`, or as `text_unread` when it got stuck. No quality was measured.
