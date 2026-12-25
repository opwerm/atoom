# The convert port

A file goes in, its text comes out. The contract is [`atoom.convert.v1alpha1.ConvertService`](../proto/atoom/convert/v1alpha1/convert.proto), the decision [record 0068](../../docs/decisions/0068-convert-is-a-port.md) (proposed). The contract is `v1alpha1`: it may change.

A driver keeps nothing between calls. The host owns the queue, the try counts, the text and its deletion. The text comes from a file that may be hostile: a host treats it as data.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | the media types, the engine (name, version, model, service, instructions, generated), the limits in force, the `build` |
| `Convert` | a client stream: one `source` (size, media type, language hints), then the bytes in `chunk` messages; one answer: pieces, extent, engine, build |

## The stream

1. The first message is the `source`, and it comes once. A chunk first, a second source, a message with neither, or no message at all is `schema`.
2. The bytes follow in order. There must be exactly `size` of them: fewer or more is `schema`.
3. A message stays below the 4 MiB a server reads of one; `convert.ChunkBytes` is 1 MiB.
4. A driver may refuse after the source, before the bytes: a media type it does not read (`kind`), an empty file (`kind`), a file over `input_bytes` (`bound`), no free place (`busy`). A source with no media type is `schema`.
5. The driver starts its engine only when the request is closed, so a call that is cancelled while bytes are sent converts nothing. A cancelled call gets no answer and leaves the driver working.

**The digest is the host's.** The contract has no digest. The host hashes while it sends, and cancels the call when the digest is not the one it expects. With the Go helper, give `Send` a reader that returns an error instead of `io.EOF` at its end: it reads to the end before it closes the request.

## Outcomes

| Reason | Code | What the host does |
| --- | --- | --- |
| (an answer with pieces) | | keeps them |
| (an answer with no piece) | | keeps the empty text: the file was read and holds none, often a scan |
| `bound` | `failed_precondition` | never with this build; again after the limit goes up |
| `kind`, `encrypted`, `broken` | `failed_precondition` | never with this build |
| `slow` | `deadline_exceeded` | tries a limited number of times |
| `killed` | `aborted` | tries a limited number of times |
| `busy` | `resource_exhausted` | tries later; not counted |
| `engine` | `unavailable` | waits; never counted against the file |
| `schema` | `invalid_argument` | a bug of the host |

A refusal holds no text, name or byte of the file. Only the reason blames a file: the code alone does not. An error with no reason (a cut connection, the caller's own deadline) blames nobody; a host still limits how often one file may end so, with a higher limit, because a file can take a driver down. `convert.Classify` sorts an error so.

`broken` is only a normal error exit of the engine. An engine that ends by a signal the driver did not send for a limit is `killed`.

## The text

- Pieces come in the order of the file, each with its place: a `page`, a `time` span or a `section`. A place without text has no piece, and a piece's text is never empty.
- The text is UTF-8 with no control character but line feed and tab.
- `input_cut`: the file has more pages or minutes than were read. More pages than the limit is not a refusal.
- `text_cut`: text of what was read was cut at `text_bytes`, on a character boundary.
- A 0 in `extent` means not known: a driver whose engine does not say how many pages a file has leaves `pages_total` 0.

## Build and limits

`build` changes with the engine, its version, its model and the driver's own rules, not with the limits. The host keeps `build` **and** the limits with every text and every refusal.

- After `build` changes, it may make everything again.
- After a limit goes up, it redoes only the files with `input_cut`, `text_cut`, `bound`, `slow` or `killed`: no other result can change.

Limits are the driver's settings, set at its start; 0 means that a limit does not apply. A host with two needs runs two instances.

## The size of the answer

The answer is one message, and the client limits what it reads. A Go client has no limit by default; the Rust client of `connectrpc` has 4 MiB. **A host whose driver keeps more than 3 MiB of text raises its client's read limit** to at least twice `text_bytes` (`convert.ClientReadLimit`). A driver refuses to start with a `text_bytes` over 16 MiB.

## Who made the text

Every answer names its engine, and the host keeps all of it with every text, and the date:

| Field | What it says |
| --- | --- |
| `name`, `version` | the program or model service, as the engine itself reports it (a host's setting when it cannot say) |
| `model` | the exact model, with its version or digest; empty for a parser |
| `service` | where the engine ran, as the host named it in the driver's settings, such as `local`: it tells which files left the house |
| `instructions` | the version or digest of the instructions a language model got |
| `generated` | a model wrote the text, so it can hold words that are not in the file |

A piece may say how sure the engine is (`confidence`) and, for speech, how likely nobody spoke (`no_speech`). Both are the engine's own estimates. The driver only reports them.

## A host in Go

```go
client := convertv1alpha1connect.NewConvertServiceClient(socket.Client(path), "http://convert", call.ClientOptions()...)
res, err := convert.Send(ctx, client, &convertv1alpha1.Source{Size: size, MediaType: "application/pdf"}, file)
var read *convert.ReadError
switch {
case errors.As(err, &read): // the host's own file: the call was cancelled
case err != nil:
	class, reason := convert.Classify(err)
}
```

Give the context a deadline that fits the driver's `wall_ms`. A host of a large `text_bytes` adds `connect.WithReadMaxBytes(convert.ClientReadLimit(textBytes))`.

## A driver in Go

`convert.Gate` holds the rules of the stream, the input limit and the places, so that no driver writes them again:

```go
gate, err := convert.NewGate([]string{"application/pdf"}, limits)
// in the handler of Convert:
res, err := gate.Do(ctx, stream, func(src *convertv1alpha1.Source) (convert.Job, error) {
	return newStagedFile(), nil // Write takes the bytes, Convert runs the engine, Close removes the file
})
```

The driver supplies:

- the `Job`: where the bytes go, the engine, and the removal of what it holds. `Convert` returns the answer or `convert.Refuse(reason, "")`: `kind`, `encrypted`, `broken`, `slow`, `killed` or `engine`. Any other error reaches the host as `engine`, with nothing of its text.
- its own wall time and the other limits of the engine; it stops when the context ends.
- `Capabilities`, with `build`, and the same engine and build on every answer.
- the text: `convert.Clean` and `convert.Cut` make it fit.
- its handler with `codec.HandlerOptions()`, so that a request that cannot be read is not echoed.
- its own isolation, when it reads hostile files ([record 0068](../../docs/decisions/0068-convert-is-a-port.md#isolation-of-a-driver-that-reads-hostile-files)), and its tests of `slow`, `killed` and `engine`, which the kit cannot order.

A place is held from the source until the job is closed, so a slow upload holds one. The gate sets no time of its own on the upload: the caller's deadline ends it.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
