# The convert port

A file goes in, its text comes out. The contract is [`atoom.convert.v1alpha1.ConvertService`](../proto/atoom/convert/v1alpha1/convert.proto), the decision [record 0068](../../docs/decisions/0068-convert-is-a-port.md). The contract is `v1alpha1`: it may change.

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
6. The upload is bounded in time ([below](#the-time-of-an-upload)): a host that stops sending loses its place.

`convert.Send` looks at the context between two reads and gives up when it has ended. **One `Read` that blocks cannot be interrupted**: a host whose reader can block (a network file) gives the reader its own deadline. A reader that gives no byte and no error 100 times in a row is `io.ErrNoProgress`. A driver may refuse before it has all bytes; a success that comes then is an error of the call, since the reader was not read to its end.

## The time of an upload

The end of a call's context does not interrupt a read of the request, so a deadline alone does not free the place of a frozen host. **A driver serves itself through `convert.NewHandler`**, which sets a read deadline on the connection or stream (`http.ResponseController`):

| Bound (`convert.Upload`) | Default | What it ends |
| --- | --- | --- |
| `Max` | 10 minutes | the whole request; a call that names a shorter timeout gets that one |
| `Idle` | 30 seconds | one read that waits; behind `socket.Serve`, which hands on whole messages, one message must arrive within it |

A passed bound is `deadline_exceeded` with no reason. The bounds hold while the request is read and never cut the conversion. They work over HTTP/1.1 and HTTP/2; over HTTP/1.1 the server also ends the call's context when a read fails, and the answer is the same.

A host that sends a large file slowly (behind `socket.Serve`, less than one `ChunkBytes` message in `Idle`) sends smaller chunks, or the driver is started with a longer `Idle`.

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
| `engine` | `unavailable` | waits; not the file's fault, but limited for each file ([below](#a-limit-for-each-file)) |
| `schema` | `invalid_argument` | a bug of the host |
| `reach` | `failed_precondition` | a bug of the host or of the wiring: the driver sends further than the call allows |
| `declined` | `failed_precondition` | the model or a filter would not answer; never with this build |
| `quota` | `resource_exhausted` | waits (`retry_after_ms`, when the service says) and slows down |
| `denied` | `permission_denied` | stops using this driver and tells a person |

The last four came with drivers that ask a model or a service ([record 0071](../../docs/decisions/0071-ai-is-a-port-for-each-task.md), section 4). A host of an earlier release reads them as an error that blames nobody.

A refusal holds no text, name or byte of the file. Only the reason blames a file: the code alone does not. An error with no reason (a cut connection, the caller's own deadline) blames nobody; a host still limits how often one file may end so, with a higher limit, because a file can take a driver down. `convert.Classify` sorts an error so.

`broken` is only a normal error exit of the engine. An engine that ends by a signal the driver did not send for a limit is `killed`. A driver that asks a server says `broken` only when the server says that it cannot read the file and has just read a known sample of the same container; `Attempt.sample_read` says whether it took the sample.

### A limit for each file

**A host counts, for each file, how often it ended in `engine`, and stops after a few:** it sets the file aside and tells a person. It does the same with `slow`, with a higher limit than for `killed`. `engine` is not the file's fault as far as the driver can tell, but a file can be what makes a server fail or take long, such as a long recording whose header hides its length. A host that waits for such a file without a limit sends it for ever, and pays for each try where the server charges.

## A doubtful language

A speech engine that guesses the language can guess wrong, and then writes words that were not said in that language. `Piece.language_confidence` is how sure the engine is of `Piece.language`, when it says. **A host marks a doubtful text; it does not throw it away.** The limit below which a text is doubtful is the host's: the value is the engine's own estimate, comparable only between answers of one engine and one build. Very short recordings, of a second or a few, are often heard in the wrong language. Unset says nothing either way: the engine does not say or was not asked, or the host named the language.

## Where the file goes

`Capabilities.data` says how far a driver sends a file: its own machine, another machine of the host's owner, or a hosted service, with the destination and the regions as the driver's settings state them. `Source.allowed_reach` is the widest the host allows for this file, and `allowed_regions`, when set, holds a hosted driver to them.

- A driver that stays on its machine takes a source that names no reach: hosts of earlier releases keep working.
- A driver that leaves its machine refuses a source with no reach or a narrower one (`reach`), before the bytes.
- A driver of an earlier release says nothing in `data` and reads neither field.

## What a call cost

A driver that asks a model or a service puts `usage` on its answer and the price it was given in `Capabilities.price`. When the file had left the driver, a refusal carries an `Attempt` detail with the engine and what was counted (`convert.AttemptOf`): the service may bill it, so a host counts it against its money limit, also when `usage` is unset, which means not known. A driver of a parser sets none of this.

## The text

- Pieces come in the order of the file, each with its place: a `page`, a `time` span or a `section`. A place without text has no piece, and a piece's text is never empty.
- The text is UTF-8 with no control character but line feed and tab. It holds none of the characters that turn the direction of text (U+202A to U+202E, U+2066 to U+2069), no byte order mark, word joiner, invisible operator or deprecated format character (U+FEFF, U+2060 to U+2064, U+206A to U+206F), no Hangul filler (U+115F, U+1160, U+3164, U+FFA0), no musical format character (U+1D173 to U+1D17A), no tag character (U+E0000 to U+E007F), no supplementary variation selector (U+E0100 to U+E01EF) and no line or paragraph separator (U+2028 and U+2029 become a line feed). `convert.Clean` does this; an ideographic variation sequence keeps only its base character. **Everything else stays**, among it other characters that show as nothing, such as the soft hyphen U+00AD and the joiners U+200B to U+200D, which some scripts need, and look-alike letters: a host still treats the text as hostile.
- `input_cut`: the file has more pages or minutes than were read. More pages than the limit is not a refusal.
- `text_cut`: text of what was read was cut at `text_bytes`, on a character boundary. `text_bytes` counts, for each piece, the bytes of its text, its language and the unit of its section, **and 128 more** (`convert.PieceBytes`) for its place, marks and framing. So many tiny pieces cannot make a large answer.
- `text_unread`: the file holds, or may hold, text that is not in the answer and that no cut explains: a part the driver leaves unread on purpose, such as the value of a password field, or one whose reading it gave up, such as a form too large for its time; each driver's page says which. With no piece, it tells "not read" from "nothing there".
- An engine may repair a damaged file and return what it recovered. That is text, not a refusal, and it can be partial without a mark.
- A 0 in `extent` means not known: a driver whose engine does not say how many pages a file has leaves `pages_total` 0.

## Build and limits

`build` changes with the engine, its version, its model and the driver's own rules, not with the limits. The host keeps `build` **and** the limits with every text and every refusal.

- After `build` changes, it may make everything again.
- After a limit goes up, it redoes only the files with `input_cut`, `text_cut`, `bound`, `slow` or `killed`: no other result can change.

Limits are the driver's settings, set at its start; 0 means that a limit does not apply. A host with two needs runs two instances.

## The size of the answer

The answer is one message, and the client limits what it reads. A Go client has no limit by default; the Rust client of `connectrpc` has 4 MiB. `text_bytes` is always set, from 1 byte to 16 MiB (a driver refuses to start otherwise), and by the rule above an answer stays within twice `text_bytes` and 64 KiB more, binary and JSON. **A host whose driver keeps more than 1.9 MiB of text raises its client's read limit** to that (`convert.ClientReadLimit`, which is never below 4 MiB).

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
gate, err := convert.NewGate([]string{"application/pdf"}, limits) // convert.WithData for a driver that leaves its machine
// in the handler of Convert:
res, err := gate.Do(ctx, stream, func(src *convertv1alpha1.Source) (convert.Job, error) {
	return newStagedFile(), nil // Write takes the bytes, Convert runs the engine, Close removes the file
})
```

The driver supplies:

- the `Job`: where the bytes go, the engine, and the removal of what it holds. `Convert` returns the answer or `convert.Refuse(reason)`: `kind`, `encrypted`, `broken`, `slow`, `killed` or `engine`, `bound` for a limit that shows only while the file is read, and for a model or a service `declined`, `quota` or `denied`. A job that had already sent the file uses `convert.RefuseSent(reason, attempt)`. The gate keeps such a refusal only when the job returns it as it is, wrapped in nothing. Any other error, the refusal of another service too, reaches the host as `engine`, with nothing of its text or field path.
- its own wall time and the other limits of the engine; it stops when the context ends.
- `Capabilities`, with `build`, and the same engine and build on every answer.
- the text: `convert.Clean` and `convert.Cut` make it fit.
- its handler from `convert.NewHandler(driver, convert.Upload{})`, which bounds the upload and does not echo a request that cannot be read.
- its own isolation, when it reads hostile files ([record 0068](../../docs/decisions/0068-convert-is-a-port.md#isolation-of-a-driver-that-reads-hostile-files)), and its tests of `slow`, `killed` and `engine`, which the kit cannot order.

A place is held from the source until the job is closed, so a slow upload holds one, at most as long as [the bounds of the upload](#the-time-of-an-upload) allow. The gate itself sets no time: the bounds are the handler's.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
