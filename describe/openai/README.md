# describe/openai

The driver of the [describe port](../docs/describe-port.md) for a model server with the OpenAI shape, such as the llama.cpp server or vLLM, with a model that takes pictures. The library is `atoom.id/describe/openai`, the program `atoom-describe-openai`.

It asks one server, with no retry. The picture goes to the address of its settings and nowhere else: no redirect is followed and no proxy is taken from the environment. No text of an answer, of the hints or of the picture is logged or put into an error.

```sh
atoom-describe-openai --socket /run/atoom/describe --address http://127.0.0.1:8080 \
  --model qwen --engine-name llama.cpp --engine-version b13709 --service local --reach machine
```

## Ways of asking

No measurement has chosen between them (`--ask`).

| `--ask` | What happens | Requests | `text_seen` |
| --- | --- | --- | --- |
| `text` (default) | the description in free text | 1 | empty; visible words are in the description |
| `text-and-scan` | a second question with the text of a scan, and the picture alone | 2 | the model's answer to it |
| `fields` | one question for both, as JSON | 1 | its second field |

With two requests the usage is of both, and `wall_ms` holds both.

## Instructions

The built-in text of the description is: "Describe this photo in 2-3 plain English sentences for search: what is shown, where it seems to be, visible text word for word. Do not guess names of people." With hints, one line more says to use a fact only for what the picture shows. A scan question has: "Write down all text on this page exactly, keep the reading order and the language, no comments." and a word for a picture with no text. The language is English. **No model of this driver was measured with these texts**, so `instructions_tested` is false. Their version is `describe-1-<ask>`.

`--instructions FILE` replaces them. The file is read at start:

```json
{
  "languages": ["en", "nl"],
  "describe": "Describe this photo in {language} for search. ...",
  "hints": "Facts follow the picture. ...",
  "text_seen": "Write down all text on this picture. ..."
}
```

`languages` and `describe` are required. With more than one language, `describe` holds `{language}`, which becomes the tag of the answer's language. The version is then `file-sha256:<digest>`. The form of the answer and the checks cannot be replaced. A file for `fields` names the two fields, `description` and `text_seen`.

## When the server fails

A server that is not reached, is loading, or answers 502, 503 or 504 is `engine`. A 500 or another status, a broken connection, or an answer that is no answer is `killed`. A token file that cannot be read or holds no token is `denied`: waiting does not repair it. [What a host does](../docs/describe-port.md#engine-and-killed).

## A picture refused as `cut`

The log line of the question, `model: a call` with `cut=true`, says in `cut_end` how the answer that reached the token limit ended, and nothing of its text. `repeats` is one piece again and again at the end, usually a repetition of the model, which a higher `--output-tokens` does not help (a page with three equal blocks can look the same); with `goes_on` a higher limit can help, and `unknown` is an answer too short to tell.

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
| `--thinking` | server's | `on` or `off`. A model that thinks spends output tokens before it answers |
| `--temperature` | 0 | of the sampling |
| `--server-shrinking` | none | how the server shrinks pictures by itself, in your words |
| `--output-tokens` | 1024 | the most one question may use |
| `--description-bytes`, `--text-seen-bytes` | 8 KiB, 16 KiB | a longer description is refused, a longer `text_seen` cut |
| `--picture-bytes`, `--picture-pixels` | 32 MiB, 52,000,000 | one picture as it comes |
| `--picture-side` | 2048 | the longer side a picture is shrunk to |
| `--wall` | 5 min | the longest one call may take |
| `--concurrency` | 1 | pictures at once |
| `--price-currency`, `--price-input-micros`, `--price-output-micros` | none | the price, per million tokens |
| `--allow-memory-read-by-same-user` | off | on AWS Lambda only: start although Lambda does not let a process close its memory, so that every extension of the function can read it ([packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open)) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags (`--allow-uid`, `--socket-gid`, `--socket-mode`) are those of [the socket guard](../../docs/socket-guard.md).

## The model server

A small vision model can misread a picture when the server gives it too few picture tokens. With the llama.cpp server, `--image-min-tokens 1024` was needed in a trial. The driver cannot set the server's options; state them with `--server-shrinking`.

## Tried with

The llama.cpp server on a processor with a model of 0.8 B parameters and generated pictures. vLLM has not been tried. No quality was measured.
