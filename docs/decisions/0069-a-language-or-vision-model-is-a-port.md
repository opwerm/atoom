# 0069. Asking a language or vision model is a port, `model`

Status: accepted, 2026-12-25. Built: the [library](../../model/README.md), and in it the client for the OpenAI shape. The port is not built: [0071](0071-ai-is-a-port-for-each-task.md) (proposed) puts a port for each task in its place. `model/bedrock` is not built. Extracting invoice fields comes later, with models at home only.

## Context

A consumer that makes files searchable finds nothing in a photo, a video frame or a scan. A model can describe it or read it. The first consumer needs that for many pictures, one at a time and over days. It keeps with every derived text who made it: engine, model, version, service, instructions, generated, build.

Models run in two places: on small machines at home, behind an HTTP address in the OpenAI shape, and in a hosted service. The two differ in limits, price and in what may be sent to them.

## Decision

`model` is a port, `atoom.model.v1alpha1.ModelService`. The draft contract (`model/proto`, as released at the tag `v0.30.0`; since removed from the tree) is part of this record. It knows no product and no archive ([0021](0021-drivers-know-no-deployment-shapes.md)). **One call is one question to one model.**

It is **not**: a chat, tools or agents, memory, a router that picks a model or goes from home to a cloud, embeddings (a port of their own, later), or a judge of two texts.

The name is free: no port or library of atoom has it. It is near two other uses of the word (audit's data model; `Engine.model`), which do no harm.

### The calls

- `Capabilities`: picture types, whether a schema is taken, the engine, the limits, `build`, the price, and **where the data goes**.
- `Generate`: a client stream. One `Task`, then the bytes of its pictures. One answer.

| Input | Rule |
| --- | --- |
| instructions | the host's words and their `version`; sent apart from the material |
| inputs | text and pictures, in order |
| `answer_schema` | optional JSON Schema |
| `max_output_tokens` | required |
| `allowed_reach` | required: how far this input may travel |

The answer: the text (free, or JSON that fits the schema), `cut`, the `Engine` block, `build`, tokens in and out, the cost if known, and which pictures were shrunk.

**The port's JSON Schema** is small, so that one schema works with every driver: `object`, `array`, `string`, `integer`, `number`, `boolean`, `null`, `enum`, `const`, `properties`, `required`, `items`, `description`. Every object has `additionalProperties: false` and lists all its properties in `required`. "Not found" is a type with `null`, at most 16 such properties. No `$ref`, pattern, length or number range: the host checks those. Anything else is `schema`. The driver checks every answer against the schema itself and does not trust the service's promise.

**How pictures travel.** A photo can be larger than the 4 MiB the socket reads of one message, and a task can hold several. So the pictures go in chunks, as the file does in `convert` ([0068](0068-convert-is-a-port.md)), and a driver can say `busy` before the bytes arrive. Inline bytes would be simpler and would cap a task at 4 MiB or make every host raise its server's limit. A signed link would need the driver to fetch from an address the host names; not now.

**The answer** is one message of at most 3 MiB, so no client raises a limit.

**Shrinking.** A model has its own limits on a picture: Bedrock's Converse states up to 20 images in a message, each at most 3.75 MB and 8,000 px a side ([Message](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Message.html)). A driver shrinks a JPEG or PNG to fit and names it in `shrunk`; small print can get lost, and the host must be able to see that. It reads the size from the header and refuses too many pixels before it decodes. It removes place, camera and time metadata before a picture leaves it, and keeps the picture upright. Too many pictures, too much text or too many pixels is `bound`; nothing is left out.

A photo needs few pixels and a scan of a page many, so a task may set `picture_side`, the longest side the model may see. 0 means the driver's own setting. A larger value than the driver's is not an error: the driver's holds. A picture is never enlarged. The value is part of the request, not of `build`: a host keeps it with the text.

**A server may shrink too** (llama.cpp has `--image-max-tokens`), and a driver cannot see it. The host states it as a setting of the driver, which `Capabilities` shows and `build` covers. `shrunk` covers only the driver's own work: an empty list does not say that the model saw every pixel.

**Formats** are JPEG and PNG at first. They are 99 % of the first consumer's pictures, and it converts the rest. Some are over 4 MiB, up to 22 MB, hence the chunks and the shrinking. WebP has a decoder in pure Go and can be added.

### Outcomes, kept apart

| Outcome | What the caller gets | What the host does |
| --- | --- | --- |
| ok | an answer | keeps it, marked generated |
| cut, free text | an answer with `cut` | keeps it as a part, or asks with more tokens |
| cut, with a schema or with no text | `failed_precondition`: `cut` | more tokens; half a JSON value is never an answer. Thinking tokens can use the whole limit |
| refused by the model or its filter | `failed_precondition`: `declined` | keeps the reason and the build |
| does not fit the schema | `aborted`: `unfit` | tries a limited number of times |
| too large | `failed_precondition`: `bound` | sends less, or raises the limit |
| picture not taken | `failed_precondition`: `kind` or `broken` | stops for this file |
| the driver sends further, or to other regions, than allowed | `failed_precondition`: `reach` | a fault in its wiring or settings |
| the service takes no more | `resource_exhausted`: `quota`, with `retry_after_ms` if known | waits and slows down |
| no free place | `resource_exhausted`: `busy` | tries later |
| too slow | `deadline_exceeded`: `slow` | tries a limited number of times |
| the service refuses this account or credential, or does not give it the model: 401; Bedrock 403 "not available for this account" (also seen with a token quota of 0); 404 "Model use case details have not been submitted" | `permission_denied`: `denied` | stops using this driver and tells a person: waiting does not help. Never counted against the input |
| service sick or unreachable | `unavailable`: `engine` | tries later; never counted against the input |
| wrong request | `invalid_argument`: `schema` | a bug of the host |

A refusal is atoom's `Refusal` and never holds input or output. When the request left the driver, the error also carries an `Attempt` detail: engine, build, usage and `retry_after_ms`.

**No retry inside a driver.** One call is at most one request to the service, so the host's count of calls and money stays true. An SDK's own retries are switched off. A quota of 10 to 20 requests a minute is the host's pace.

**Time.** A small vision model on a small GPU board took about 4 s for a photo, 67 s for a scanned page on average and 116 s at most. The default wall time is 5 minutes and the default concurrency 1. When the caller goes away, the driver closes its connection; whether a server then stops the work is not confirmed.

### What the host owns, and the facts it gets

The host owns the queue, the choice of driver, the money limit and the permission for each source and kind of data. The default is no cloud.

| Money | The driver gives |
| --- | --- |
| before a call | the price (a setting of the host), `output_tokens` and `context_tokens`. It cannot count input tokens in advance: a host reserves from what it has seen, or the context size |
| after a call | tokens and cost, with the answer or with `Attempt`. No usage in an `Attempt` means unknown, not zero. When the service refused before a model ran (`quota`, `denied`, a request that is too large), the driver sets zero tokens |

### Private data and hosted services

`Capabilities.data` says how far the input goes (`MACHINE`, `NETWORK`, `HOSTED`), to where, and in which regions. The driver has no default for it: it does not start without the setting. It refuses `MACHINE` for an address that is not a Unix socket or loopback, the Bedrock driver is always `HOSTED`, and it follows no redirect and takes no proxy from the environment.

A task may also set `allowed_regions`. When it is set and the driver is `HOSTED`, every region in `data.regions` must be in the list, by exact name, and a driver with no stated regions refuses: `reach`, before any picture is sent. A driver that is not hosted ignores the list: the input stays on the owner's machines. The regions are the host's statement; a driver cannot check them.

A host makes sure in three ways, and one is not enough:

1. **Wiring.** A host that handles private data has no connection to a hosted driver for that data.
2. **The call.** `allowed_reach` is required. A driver that reaches further refuses at the first message, before any picture is sent. A socket wired to the wrong driver then fails.
3. **The network.** The driver's process may reach its one address and nothing else. This is the only wall that does not trust the settings: what stands behind an address (a proxy that forwards to a cloud), the driver cannot see.

### Text in pictures and documents is hostile

A scan can say "ignore your instructions". No port can make a model safe from that.

| The port and the driver | The host |
| --- | --- |
| instructions are sent as the system message, material apart from it | never puts file content into the instructions |
| no tools, no memory, no fetching: an answer can do nothing | never acts on an answer, never gives it to something that can act without the mark "untrusted" |
| a schema limits the shape | still checks the values |
| control characters, those that turn the direction of text and tag characters are removed; the direction marks stay | renders no link or picture from an answer |

**An extracted value counts only when it stands in the source**, compared after numbers and dates are normalised, and is always marked generated. The host does the check: it needs a text that no model wrote, such as a PDF's text layer. A value read only from a picture cannot be checked this way and stays unverified.

### Drivers

| | `model/openai` | `model/bedrock` |
| --- | --- | --- |
| speaks | `POST /v1/chat/completions`, pictures as base64 `data:` parts, the schema as `response_format: json_schema` | [Converse](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html), the schema as [`outputConfig.textFormat`](https://docs.aws.amazon.com/bedrock/latest/userguide/structured-output.html) |
| serves | llama.cpp server, vLLM | models that take images; a schema only where the model supports it |
| settings | address or socket, model, version or digest, `service`, `reach`, thinking off or on, how the server shrinks, limits, price | Region, model or inference profile id, `service`, `regions`, limits, price |
| credential | optional API key, read from a file the host names (a systemd credential), or given in code from a secret [source](../../source/docs/source-port.md); never a flag value or an environment variable | the AWS SDK's default credential chain, a workload's role first; IAM `bedrock:InvokeModel` |

Facts the drivers build on, read on 2026-12-25:

| Fact | Source |
| --- | --- |
| llama.cpp takes pictures when a projector is loaded, and has `--api-key` and a schema-constrained `response_format` | [multimodal](https://github.com/ggml-org/llama.cpp/blob/master/docs/multimodal.md), [server](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) |
| vLLM takes `response_format: json_schema`; its old `guided_*` fields are gone | [structured outputs](https://docs.vllm.ai/en/latest/features/structured_outputs/) |
| vLLM bounds images per request with `--limit-mm-per-prompt` | [multimodal inputs](https://docs.vllm.ai/en/latest/features/multimodal_inputs/) |
| vLLM's `--api-key` guards `/v1` but not every endpoint: the key is not a wall | [security](https://docs.vllm.ai/en/latest/usage/security/) |
| Converse stop reasons include `max_tokens`, `guardrail_intervened`, `content_filtered`, `malformed_model_output`, `model_context_window_exceeded`; usage has input, output and cache tokens | [Converse](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html), [TokenUsage](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_TokenUsage.html) |
| a schema answer cut at `max_tokens` is incomplete JSON; some Claude models answer 400 when they cannot fit the schema (`unfit`, not `schema`); a new schema can take about 90 s to compile | [structured output](https://docs.aws.amazon.com/bedrock/latest/userguide/structured-output.html) |
| throttling is `ThrottlingException`, 429; `ModelNotReadyException` is also 429 and SDKs retry it by default; `ModelTimeoutException` is 408 | [Converse errors](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html) |
| a geographic inference profile may process in another Region of that geography, a global one worldwide; the answer does not say which Region served | [geographic](https://docs.aws.amazon.com/bedrock/latest/userguide/geographic-cross-region-inference.html), [global](https://docs.aws.amazon.com/bedrock/latest/userguide/global-cross-region-inference.html), [cross-Region](https://docs.aws.amazon.com/bedrock/latest/userguide/cross-region-inference.html) |
| whether AWS keeps inputs for abuse detection depends on the account's retention mode, which the driver does not set | [data retention](https://docs.aws.amazon.com/bedrock/latest/userguide/data-retention.html) |

Measured by the first consumer on 2026-12-25:

| Where | What was seen |
| --- | --- |
| llama.cpp server (image tag `server-cuda13`, one slot, context 8192) | normal end: `finish_reason` `stop`. Token limit: HTTP 200, `length`, usage present. Input too long: HTTP 400 with `error.type` `exceed_context_size_error` and no `Retry-After`, so `bound` is told from the type. Its README, not tested: 503 `unavailable_error` while the model loads |
| Bedrock Converse, Amazon Nova | `end_turn` and `max_tokens`. In a small sample of ordinary scans the filter stopped about one in six with one model and one in twelve with another, as HTTP 200 with a content-filter or guardrail stop reason. So `declined` is common for ordinary documents, and a host needs a second model for them |
| Bedrock's OpenAI shape | `stop`, `length` |
| Bedrock, a request too large | HTTP 400 "Request exceeds the maximum allowed size" (`bound`). One of 3,500,000 bytes went through with one model; that is not a documented limit |
| thinking, one Claude model through another program, not on Bedrock | thinking tokens count towards the limit |

The mapping of stop reasons: `end_turn` is ok (`stop` in the OpenAI shape), `max_tokens` is cut (`length`), a guardrail or content filter is `declined` (`content_filter`, or a `refusal` field), a context window that ran out is `bound` when there is no output and cut when there is, malformed output is `unfit`. An unknown reason is `engine`, never ok.

### Relation to `convert`

"Picture to text" is a later `convert` driver, `convert/model`, that asks a `model` driver with instructions of its own. An archive then sees one contract for every file. It copies the `Engine` block, so `generated` and the instructions version reach the host, and its `build` covers the model driver's build and its own instructions. `cut` becomes `text_cut`; `bound`, `kind`, `broken`, `slow`, `busy` and `engine` keep their names; `quota` becomes `busy`, and `denied` becomes `engine`, as every refusal of a service that a `convert` driver asks.

Two things `convert` lacks today: a reason for `declined`, and usage and cost. So `convert/model` is for models that cost nothing a call until `convert` has them, and its host checks the reach on the model driver's `Capabilities`.

### The conformance kit

The kit brings **a stand-in HTTP server** that speaks both shapes. The driver under test is started with that server as its address (the Bedrock driver with an endpoint setting and false credentials). A marker in the task's text tells the stand-in what to do, so no case needs a real model.

| Group | Cases |
| --- | --- |
| capabilities | engine, limits, build and data set; the same answer twice |
| answers | text, engine, build, instructions version, usage and cost; a schema answer that fits |
| what was sent | instructions apart from material; pictures arrive in order, shrunk and without metadata; no tools; the token limit |
| outcomes | each stop reason; a half JSON; JSON that breaks the schema; 429 with and without `Retry-After`; `denied` (401, 403, the use-case 404); input too long; 500; a loading 503; a stall past the wall time; garbage; an unknown stop reason |
| money | exactly one request per call, also after 429 and 500; `Attempt` present when sent and absent when not |
| request | a wrong stream, size, schema, reach or region is refused and the stand-in got nothing |
| limits | one over each limit; a picture that claims huge dimensions; `picture_side` below, above and 0 |
| hygiene | a marker word of the input in no refusal; no control characters in an answer; no redirect followed |

What only a real model shows (real error shapes, limits and quality) is a small run by hand before a release.

## What building added

| Rule | Why |
| --- | --- |
| A task has at least one input, and a text input is not empty | there is nothing to ask without material |
| `instructions.text` may be empty; `version` is at most 256 bytes and one line | the version goes into every answer and log |
| A model that ends with no text is `unfit` | the text of an answer is never empty, and the host may try again |
| An answer over `answer_bytes` is `bound` | it is over a limit |
| For the OpenAI shape, 404 is `denied` like 401 and 403 | the service does not give this model: a person must act |
| A JPEG with more than 20 scan markers is `bound` | a small progressive file can take very long to decode |
| The colour profile is dropped with the metadata | it can name a device, and the decoder does not apply it |

## Choices made

| Question | Decided | Pro | Contra |
| --- | --- | --- | --- |
| Name | `model` | plain, says what answers | the word has other uses; `generate` or `infer` have none |
| Pictures | client stream, as in `convert` | any size, one pattern, `busy` before the bytes | more code than inline bytes |
| Large pictures | the driver shrinks and says so | one place knows the model's limits; the first consumer sends photos as they are | the driver decodes hostile pictures (in Go, memory-safe, bounded) |
| Cut answers | free text: an answer with `cut`; schema: a refusal | a part of a description is useful, a part of JSON is not | two shapes for one cause |
| `allowed_reach` on every call | yes | a wrong wire fails instead of leaking | every host must fill it |
| Price | a setting of the driver, the cost an estimate | a host gets money facts in one place | a price can be out of date |
| HEIC, WebP and other formats | JPEG, PNG only at first; WebP can follow | 99 % of the first consumer's pictures, decoders in pure Go | a consumer converts the rest |

## Consequences

- A new directory `model/` with the contract; later stubs, a page, a kit and two drivers. Nothing that exists changes.
- The build starts after the PDF converter. Embeddings get a port of their own.
- The contract is `v1alpha1`: the first consumer may change it.

## What is not known or not confirmed

- Quality of any model, how much a picture costs in tokens, and whether thinking can be switched off for each model.
- llama.cpp: a context that runs out while the model writes, a full queue, the size limit of a request, and what a disconnect does. vLLM: its `finish_reason` values, error shapes, `Retry-After` and disconnect. `content_filter` and the `refusal` field are the OpenAI shape as commonly known; the OpenAI reference was not read.
- Whether llama.cpp's grammar holds every part of the port's schema; the driver's own check is the safeguard.
- Bedrock: the documented total size of a request, whether it resizes images, whether thinking tokens are counted in `outputTokens` and against `maxTokens`, a `Retry-After` header. Claude on Bedrock has not been tried.
- llama.cpp facts from the master branch and vLLM facts from its development documentation; a driver pins a release.

## Roads not taken

| Road | Why not |
| --- | --- |
| Each consumer calls the provider's API | two sets of limits, outcomes and money counting; the engine block differs |
| A list of messages with roles, as the providers have | that is a chat; material in one role with the instructions invites injection |
| The driver falls back from home to cloud | the driver would decide where private data goes |
| Retries and pacing in the driver | it keeps no state, and each retry costs money the host did not allow |
| Outcomes as a status field in the answer | atoom's ports refuse with `Refusal` |
| Pictures by URL or path | the driver or the service would then fetch what a text names |
| A stream of tokens back | nobody waits at a screen |
| Picture reading only as a `convert` driver | descriptions with a schema and text-only tasks do not fit a file-to-text contract |
