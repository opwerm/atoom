# The describe port

A picture goes in, a description of it for search comes out. The contract is [`atoom.describe.v1alpha1.DescribeService`](../proto/atoom/describe/v1alpha1/describe.proto), the decision [record 0071](../../docs/decisions/0071-ai-is-a-port-for-each-task.md). The contract is `v1alpha1`: it may change.

A host never asks a model anything. The driver holds the model, the instructions, the form of the answer and the checks. A driver keeps nothing between calls; the host owns the queue, the try counts, the money limit and the permission for each kind of picture. The answer may repeat words of a hostile picture: a host treats it as data.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | picture types, languages, engine, `build`, limits, where the picture goes, price, `instructions_tested` |
| `Describe` | a client stream: one `source` (size, media type, language, reach, regions, hints), then the bytes in `chunk` messages; one answer |

## The stream

1. The first message is the `source`, and it comes once. A chunk first, a second source, a message with neither, or no message at all is `schema`.
2. The bytes follow in order, exactly `size` of them: fewer or more is `schema`.
3. A message stays below the 4 MiB a server reads of one.
4. A driver may refuse after the source, before the bytes: a type it does not take or an empty picture (`kind`), a language it does not have (`kind`), a size over `picture_bytes` or hints over 1 KiB (`bound`), a narrower `allowed_reach` (`reach`), no free place (`busy`). No media type or no `allowed_reach` is `schema`.
5. The driver asks its model only when the request is closed. A call that is cancelled while bytes are sent asks nothing.
6. The upload is bounded in time: one message must arrive within 30 seconds, the whole request within 10 minutes.

## The source

| Field | What it says |
| --- | --- |
| `size`, `media_type` | the length, and what the host believes the picture is; the driver checks the bytes |
| `language` | BCP 47 of the answer; empty: the first of the driver's `languages`. A tag is served by its primary language: `en-GB` by `en` |
| `allowed_reach` | required: the machine, the network or a hosted service. A driver that sends further refuses, and sends nothing |
| `allowed_regions` | for a hosted driver: the regions that may process the picture |
| `hints` | facts of the host, such as a date or a place, at most 1 KiB. They go to the model as material, never as instructions |

## The answer

| Field | What it says |
| --- | --- |
| `description` | never empty; no control character but line feed and tab, and none of the other characters that [the convert port](../../convert/docs/convert-port.md) keeps out of a text |
| `text_seen` | text visible in the picture, as the model read it; may be empty. It is no transcript: who wants the text of a scan uses [`convert`](../../convert/README.md) |
| `text_seen_cut` | there was more |
| `language`, `engine`, `build` | who made it, in which language |
| `usage` | tokens and cost of every question of the call together; an unset count is not known |
| `shrunk` | set when the picture was made smaller before it left the driver |
| `hints_given` | hints went to the model: a name or a place in the description may come from them. A host that searches the text knows it from this field |

## Outcomes

| Reason | Code | What the host does |
| --- | --- | --- |
| (an answer) | | keeps it, with engine and build |
| `bound`, `kind`, `broken` | `failed_precondition` | never with this build (`bound`: again with less, or after the limit goes up) |
| `declined` | `failed_precondition` | never with this build |
| `cut` | `failed_precondition` | again only with a driver that allows more output tokens |
| `unfit` | `aborted` | tries a limited number of times |
| `slow` | `deadline_exceeded` | tries a limited number of times |
| `quota` | `resource_exhausted` | waits (`Attempt.retry_after_ms`) and slows down |
| `busy` | `resource_exhausted` | tries later; not counted |
| `denied` | `permission_denied` | stops using the driver and tells a person |
| `engine` | `unavailable` | pauses; not counted ([below](#engine-and-killed)) |
| `killed` | `aborted` | sends a sample, then tries a limited number of times ([below](#engine-and-killed)) |
| `reach`, `schema` | `failed_precondition`, `invalid_argument` | a bug of the host, or of its wiring |

A refusal holds no byte of the picture, of the hints or of an answer. When the request left the driver for the model, the error also has an `Attempt` detail (`describe.AttemptOf`): the service may bill it. An error with no reason (a cut connection, the caller's own deadline) blames nobody, and the model may have been asked. `describe.Classify` sorts an error so.

### `engine` and `killed`

| Reason | Code | What happened | What the host does |
| --- | --- | --- | --- |
| `engine` | `unavailable` | the driver's engine or model server cannot work now: not reached, loading (503), 502, 504, or a failed self-check | pauses the task, never counts it against an input, and tells a person when it lasts |
| `killed` | `aborted` | the request got there, or the driver was at work on it, and failed with nothing to say why: 500 or another unknown status, a connection that broke, an unreadable or oversized answer | sends a small sample that it knows is good. If that fails too, it was the server: nothing is counted. Else counts it against the picture and tries a limited number of times |

A power cut or a server stopped in the middle gives `killed` to an innocent picture, so the sample comes first. The next call after a server died answers `engine` when the server is not reached; behind a forwarder that accepts a connection and then closes it, it can stay `killed`, which is why the host sends the sample.

**A driver of an earlier release** answers `engine` for both: while a host has one, it counts `engine` for each picture too, with a high limit. **A host of an earlier release** that does not know the word `killed` (of the `describe` port) sorts it with `Classify` as `Unexplained`, which blames nobody; hosts of `convert` and `transcribe` know it already.

## Build

`build` changes with the engine, its version and model, the instructions and the driver's own rules and settings that change an answer; not with the limits, the address or the price. A host keeps it with every description and every refusal.

`instructions_tested` is true only when the instructions were measured with that model.

## A host in Go

```go
client := describev1alpha1connect.NewDescribeServiceClient(socket.Client(path), "http://describe", call.ClientOptions()...)
res, err := describe.Send(ctx, client, &describev1alpha1.Source{
	Size: size, MediaType: "image/jpeg", AllowedReach: describev1alpha1.Reach_REACH_MACHINE,
}, file)
var read *describe.ReadError
switch {
case errors.As(err, &read): // the host's own file: the call was cancelled
case err != nil:
	class, reason := describe.Classify(err)
}
```

Give the context a deadline that fits the driver's `wall_ms`.

## A driver in Go

```go
call, err := describe.Start(ctx, stream, languages)            // the source, its language and hints
task := call.Task(instructions, version, maxOutputTokens, "")  // the picture, and the hints as material
res, err := model.Do(ctx, gate, task, call.Chunks, ask)        // reach, limits, places, the picture
if err != nil {
	return nil, describe.Refusal(err)                          // the fields of this contract, and the Attempt
}
```

`ask` makes the answer with `call.Response` and its refusals with `model.Refuse`. The handler comes from `describe.NewHandler`, which bounds the upload and does not echo a request that cannot be read. [The library `model`](../../model/README.md) holds the gate.

## Drivers

| Driver | How |
| --- | --- |
| [`openai`](../openai/README.md) | a model server with the OpenAI shape, at home |
| `bedrock` | planned: a hosted model |

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
