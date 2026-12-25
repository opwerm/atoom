# model/openai

The driver of the [model port](../docs/model-port.md) for servers with the shape of the OpenAI chat completions: the [llama.cpp server](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md), [vLLM](https://docs.vllm.ai/) and others. It is pure Go.

```
atoom-model-openai serve --socket /run/atoom/model.sock \
  --address http://127.0.0.1:8080 --reach machine --service local \
  --model qwen --engine-name llama.cpp --engine-version b13709
atoom-model-openai --version
```

`atoom.id/model/openai` is the library (`New`, `Handler`).

## What it sends

One `POST /v1/chat/completions` for each call: the instructions as the system message, the material in order in one user message (pictures as base64 `data:` parts), `max_tokens`, `temperature`, the schema as `response_format: json_schema` and, when `--thinking` is set, `chat_template_kwargs.enable_thinking`. No tools and no stream. No retry, no redirect, no proxy from the environment.

## Outcomes

| What the server did | Answer |
| --- | --- |
| `finish_reason` `stop` | the answer |
| `length` | free text with `cut`; with a schema or no text, `cut` |
| `content_filter`, or a `refusal` | `declined` |
| any other ending, a body that cannot be read, 3xx, 400, 500, 502, 503, 504 | `engine` |
| 400 `exceed_context_size_error` or `context_length_exceeded`, 400 `BadRequestError` for `input_tokens` or `input_text`, 413, an answer too large | `bound` |
| 401, 403, 404 | `denied` |
| 429 | `quota`, with `retry_after_ms` from `Retry-After` |
| 408, or nothing within `--wall` | `slow` |

The content of the server's message is the text: a server that puts the model's thinking into it, and not beside it, gives it into the answer.

A server with a full queue that answers 503 looks like a server that is loading: `engine`. vLLM's `BadRequestError` for a too long input is taken from its source and was not measured; where its engine refuses without naming a parameter (some inputs with pictures may), the outcome is `engine`.

## Against a real server

Tried once with the llama.cpp server (build b13709, on a processor) and Qwen3.5 0.8B with its projector. These worked: free text, an answer with a schema, also with thinking on, a picture, thinking on and off, a cut answer, a too long input, a cancel (the server stops the task) and a server that is still loading (503, `engine`). To know:

- The model of this trial thinks unless told not to, and its thinking counts against `max_output_tokens`: with a small limit and no `--thinking off` the outcome is `cut`.
- llama.cpp does not count the thinking tokens apart, so `reasoning_tokens` stays unset.
- llama.cpp answers under any `--model` name. The answer's `engine` says what the flags say, not what the server loaded.
- Where the prompt and `max_tokens` do not fit the context together, llama.cpp ends the answer at the context's end: `cut`.
- Start a Qwen vision model with `--image-min-tokens 1024`: without it the trial's model misread large plain letters.

vLLM was not tried.

## Settings

| Flag | Default | Meaning |
| --- | --- | --- |
| `--address` | required | `http://host:port`, `https://host/prefix` or `unix:/path`; no credential, query or fragment |
| `--reach` | required | `machine`, `network` or `hosted`. `machine` only for a Unix socket or loopback |
| `--region` | required for `hosted` | where the service may process the input (repeatable) |
| `--allow-plain-http` | off | http without TLS to an address that is not loopback |
| `--model` | required | the model the server is asked for |
| `--model-version` | | its version or digest |
| `--engine-name` | `openai-compatible` | the serving program |
| `--engine-version` | required | its version |
| `--service` | required | where the model runs, as every answer says |
| `--token-file` | | the file of the bearer token, read at each call, such as a systemd credential |
| `--thinking` | | `on` or `off`; unset leaves it to the server |
| `--temperature` | 0 | 0 to 2 |
| `--server-shrinking` | | how the server shrinks pictures itself, such as `image-max-tokens=1024` |
| `--text-only` | off | the model takes no pictures |
| `--text-bytes` | 256 KiB | instructions, texts and schema |
| `--pictures` | 8 | pictures in one task |
| `--picture-bytes` | 32 MiB | one picture as it comes |
| `--picture-pixels` | 52,000,000 | width times height of one picture |
| `--picture-side` | 2048 | the longer side a picture is shrunk to |
| `--output-tokens` | 8192 | the most a task may ask for |
| `--context-tokens` | 0 | the server's context, only shown in `Capabilities` |
| `--answer-bytes` | 1 MiB | at most 3 MiB |
| `--wall` | 5m | one call, from the last byte of its pictures |
| `--concurrency` | 1 | calls at once |
| `--price-currency`, `--price-input-micros`, `--price-output-micros` | no price | millionths of the currency for a million tokens |

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`, `--allow-any-uid`) are those of [the socket guard](../../docs/socket-guard.md).

**Memory.** With the defaults, one call can need up to about 1 GiB while a very large progressive JPEG is decoded; an ordinary 12-megapixel photo needs about 60 MiB.

**The network is the last wall.** Let the process reach its one address and nothing else. An `https` server needs a certificate of an authority the system trusts.

**The log** has one line for each call that was to be sent: outcome, HTTP status, counts and time. Never an input, an answer, the server's error text or the token.

## Tests

`go test ./...`: the [conformance kit](../conformance/README.md) against a stand-in on the loopback, in process and through the socket of the program. `conformance.sh` is part of `just conformance`. No model is called.

## Licence

atoom is MIT. The program also holds connectrpc.com/connect (Apache-2.0), google.golang.org/protobuf (BSD-3-Clause) and golang.org/x/sys (BSD-3-Clause).
