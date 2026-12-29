# convert/scan-blocks

The driver of the [convert port](../docs/convert-port.md) that reads the text of a picture, such as a scan, block by block. A layout server finds the blocks of the page and their reading order; the driver cuts them out and asks a vision model on a server with the OpenAI shape (llama.cpp, vLLM) for the text of one at a time ([record 0098](../../docs/decisions/0098-a-page-is-cut-into-blocks-before-it-is-read.md)). The library is `atoom.id/convert/scan-blocks`, the program `atoom-convert-scan-blocks`.

A picture (JPEG or PNG) is one page and gives at most one piece. The text is a model's: it can hold words that are not in the picture (`engine.generated`). No request is sent again. The picture goes to the addresses of the settings and nowhere else: no redirect is followed and no proxy is taken from the environment. No text of an answer or of the picture is logged or put into an error.

```sh
atoom-convert-scan-blocks --socket /run/atoom/scan \
  --layout-address http://127.0.0.1:8090 --layout-reach machine --layout-build BUILD \
  --address http://127.0.0.1:8080 --reach machine \
  --model NAME --engine-name llama.cpp --engine-version b13709 --service local
```

## The steps

1. The driver decodes the picture, with the limits of `--picture-bytes` and `--picture-pixels`, and turns it upright by its EXIF orientation. Nothing is sent of a picture that cannot be decoded.
2. It sends the file as it came to the layout server: `POST /v1/layout`, `Content-Type: image/png` or `image/jpeg`. The answer names its `build`, the `width` and `height` of the upright picture, and the `pieces` in reading order, each with a `label`, its `boxes` (`[x0, y0, x1, y1]`, `x1` and `y1` not included) and, between the boxes, its `aligns` (`left`, `right` or `center`). The build must be `--layout-build` and the size that of the driver's picture, else `engine`.
3. It cuts each piece. Several boxes of one piece become one picture, one under the other on white. A piece is sent as a PNG, so no pixel is lost.
4. It asks the model for one piece at a time, in the reading order, at temperature 0. Pieces with the label `image`, `header_image`, `footer_image`, `chart` or `seal` are not read.

| Label | The words to the model |
| --- | --- |
| `table` | `Table Recognition:` (`--words-table`) |
| `display_formula`, `inline_formula` | `Formula Recognition:` (`--words-formula`) |
| any other | `OCR:` (`--words-text`) |

The version of the words (`engine.instructions`) is `blocks-1`, or `words-sha256:<digest>` when one of them was changed. The words, the model and the layout build are part of the `build`.

## The text

The texts of the pieces, with an empty line between them. A table that the model writes in OTSL (`<fcel>`, `<ecel>`, `<lcel>`, `<ucel>`, `<xcel>`, `<nl>`) becomes one line a row with a tab between cells; a joined cell's text comes once, and its further places stay empty; a tab or a line end inside a cell becomes a space. Other text stays as it is. A formula stays as LaTeX.

## What the host reads

| What happened | The answer |
| --- | --- |
| text | one piece, page 1 |
| no block with text | no piece |
| a piece ran into its token limit | what came, with `text_cut` |
| the model got stuck on a piece and only repeated itself ([record 0087](../../docs/decisions/0087-an-answer-that-only-repeats-itself-is-ended.md)) | the good start of that piece and the other pieces, with `text_unread` |
| the model server refuses some pieces with 400, or answers it with nothing | the other pieces, with `text_unread` |
| more text than `--text-bytes` | cut, with `text_cut` |
| the model or a filter would not answer | `declined` |
| a server takes no more calls, refuses the credential, or is too slow | `quota`, `denied`, `slow` |
| a server is not reached, is loading, or answers 502, 503 or 504 | `engine` |
| the layout server is of another build, or sees another size of the picture | `engine` |
| the layout server answers 400, or 413 | `broken`, `bound` |
| the model server refuses every piece with 400 | `killed`: more likely the wrong server than a page with nothing on it |
| a server fails (500 or another status), breaks the connection, or answers what is no answer | `killed` |
| not a picture of the kind said, damaged, over a limit | `kind`, `broken`, `bound` |

A refusal ends the whole page: no part of it is answered. A refusal of a call whose picture reached a server has an `Attempt` detail, with the tokens of all pieces asked so far.

`usage` is the sum over the pieces. A count that is not known for one piece is unset for the page: so it is after a hang-up on a loop.

## Where the file goes

`--reach` is that of the model server and `--layout-reach` that of the layout server (`machine` or `network`: it is never a hosted service). The capabilities say the wider of the two, and a source that may not travel that far is refused (`reach`) with nothing sent to either. `data.destination` names both, the layout server first: `host:port, host:port`, or one when they are the same.

## Settings

| Flag | Default | What it is |
| --- | --- | --- |
| `--layout-address` | required | `http://host:port`, `https://...` or `unix:/path` |
| `--layout-reach` | required | `machine` (a Unix socket or loopback only) or `network` |
| `--layout-build` | required | what the layout server must say its build is |
| `--layout-allow-plain-http` | off | http without TLS to a layout server that is not loopback |
| `--address` | required | the model server, in the same forms |
| `--reach` | required | `machine`, `network` or `hosted` |
| `--allow-plain-http` | off | http without TLS to a model server that is not loopback |
| `--model`, `--model-version` | required, none | the model the server is asked for |
| `--engine-name`, `--engine-version` | `openai-compatible`, required | the serving program |
| `--service` | required | where the model runs, as every answer says |
| `--region` | none | for `hosted`: a region that may process the picture (repeatable) |
| `--token-file` | none | a bearer token of the model server, read at each call |
| `--thinking`, `--server-shrinking` | server's, none | as in [describe/openai](../../describe/openai/README.md) |
| `--words-text`, `--words-table`, `--words-formula` | [above](#the-steps) | what the model is asked of a block |
| `--output-tokens` | 4000 | the most one piece may use, thinking included |
| `--text-bytes` | 64 KiB, at most 1 MiB | the text that is kept |
| `--picture-bytes`, `--picture-pixels` | 32 MiB, 52,000,000 | one picture as it comes; `input_bytes` is the first |
| `--picture-side` | 8192 | the longer side a piece is shrunk to |
| `--wall` | 20 min | the longest one page may take, all its pieces together |
| `--concurrency` | 1 | pages at once; the pieces of one page are asked one after another |
| `--price-currency`, `--price-input-micros`, `--price-output-micros` | none | the price, per million tokens |
| `--allow-memory-read-by-same-user` | off | as in [packages](../../docs/packages.md#a-program-whose-memory-lambda-leaves-open) |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller ([telemetry](../../otel/README.md)) |
| `--otel-allow-plain-http` | off | send telemetry over `http` without TLS to a collector that is not loopback |

The socket flags are those of [the socket guard](../../docs/socket-guard.md).

The model server must be able to answer in pieces (`stream`), or it answers in one piece and a loop runs to the token limit.
