# The transcribe port

A recording goes in, what is said in it comes out, by time and in one language. The contract is [`atoom.transcribe.v1alpha1.TranscribeService`](../proto/atoom/transcribe/v1alpha1/transcribe.proto), the decision [record 0074](../../docs/decisions/0074-voice-is-a-port-of-its-own.md). The contract is `v1alpha1`: it may change. Documents, such as PDF and pictures of pages, are [the convert port](../../convert/docs/convert-port.md).

A driver keeps nothing between calls. The host owns the queue, the try counts, the text and its deletion. The text comes from a recording that may be hostile: a host treats it as data.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | the media types, the engine (name, version, model, service, instructions, generated), the limits in force, the `build`, where the recording goes (`data`) and the price |
| `Transcribe` | a client stream: one `source` (size, media type, language hints, the allowed reach), then the bytes in `chunk` messages; one answer: segments, language, extent, engine, build, usage |

## The stream

1. The first message is the `source`, and it comes once. A chunk first, a second source, a message with neither, or no message at all is `schema`.
2. The bytes follow in order. There must be exactly `size` of them: fewer or more is `schema`.
3. A message stays below the 4 MiB a server reads of one; `transcribe.Send` makes chunks of 1 MiB.
4. A driver may refuse after the source, before the bytes: a media type it does not read (`kind`), an empty file (`kind`), a file over `input_bytes` (`bound`), a reach that is not allowed (`reach`), no free place (`busy`). A source with no media type is `schema`.
5. The driver starts its engine only when the request is closed, so a call that is cancelled while bytes are sent reaches no engine.
6. The upload is bounded in time: a host that stops sending loses its place.

`transcribe.Send` looks at the context between two reads and gives up when it has ended. **One `Read` that blocks cannot be interrupted**: a host whose reader can block gives the reader its own deadline.

A driver serves itself through `transcribe.NewHandler`, which bounds the upload: 30 seconds for one read that waits and 10 minutes for the whole request (`transcribe.Upload`), and it never cuts the call to the engine. A passed bound is `deadline_exceeded` with no reason.

**The digest is the host's.** The contract has none. The host hashes while it sends, and cancels the call when the digest is not the one it expects.

## Language

`Source.languages` is an optional hint: the BCP 47 tags the host expects in the recording. A driver may use it, such as to tell its engine one language instead of letting it guess.

`TranscribeResponse.language` is the language of the recording, one for the whole: a speech engine gives one for a recording, so a segment carries none. It is empty when not known. `language_confidence` is how sure the engine is of it, 0 to 1, when it says; unset says nothing either way (the engine does not say or was not asked, or the host named the language).

**A recording without speech has no segment and no language.** It is an answer, never an error, and never the language of an earlier recording: some engines repeat the one before when they hear nothing, and the driver clears it. So an answer with no segment has an empty `language` and no `language_confidence`.

## Doubtful text

A speech engine that guesses the language can guess wrong, and then writes words that were not said in that language. It can also write words where nobody spoke. A host marks such a text; it does not throw it away. Three estimates of the engine help, each only as far as the engine says it:

| Field | What it is |
| --- | --- |
| `language_confidence` | how sure the engine is of the language. Very short recordings, of a second or a few, are often heard in the wrong one |
| `Segment.confidence` | how sure the engine is of the segment's text |
| `Segment.no_speech` | how likely nobody spoke in it |

The limits below or above which a text is doubtful are the host's: the values are the engine's own estimates, comparable only between answers of one engine and one build. The driver only reports them.

## The answer

- `segments` come in the order of the recording, each with its `time` span in milliseconds. A segment's text is never empty.
- The text is UTF-8 with no control character but line feed and tab, and without the characters that turn the direction of text or show as nothing in a harmful way (the list of [`model.Clean`](../../model/README.md), the same as of the convert port). A host still treats it as hostile.
- `extent`: `total_ms` of the recording and `read_ms`, what was read of it; 0 means not known. `input_cut`: the recording is longer than was read. Longer than the limit is not a refusal. `text_cut`: text of what was read was cut at `text_bytes`, on a character boundary. `text_bytes` counts, for each segment, the bytes of its text **and 128 more** (`transcribe.SegmentBytes`).
- `engine`, `build`: in every answer, also one with no segment.

### Speech with no text

An engine can hear speech and give no text for it. `extent.unread` says where ([record 0101](../../docs/decisions/0101-the-transcribe-port-says-where-speech-has-no-text.md)):

| `extent.unread` | What it says |
| --- | --- |
| unset | the engine does not report it. Nothing is known: speech may be lost |
| set, no `times` | the engine reports that it knows of no lost speech |
| set, with `times` | speech was heard there and the answer has no text for it |

The `times` come in the order of the recording, without overlap, within it, at most 1024 (`transcribe.MaxUnread`); they do not count towards `text_bytes`. A driver whose engine names more joins the rest into the last one, which can then cover speech that was read. A time that starts after what `duration_ms` keeps is left out: `input_cut` says it. It is the engine's own report and no proof: music or noise can look like speech, and a time of which only a part of the text is missing need not be listed. So it is no refusal. A host that must lose no speech marks the text and has a person listen there. An answer with no segment and with `times` means that speech was heard and none of it was written down.

## Outcomes

| Reason | Code | What the host does |
| --- | --- | --- |
| (an answer with segments) | | keeps them |
| (an answer with no segment) | | keeps the empty text: the recording was read and nothing of what was said is in it ([speech with no text](#speech-with-no-text) says whether some was heard) |
| `bound` | `failed_precondition` | never with this build; again after the limit goes up |
| `kind`, `broken` | `failed_precondition` | never with this build |
| `slow` | `deadline_exceeded` | tries a limited number of times |
| `killed` | `aborted` | sends a sample, then tries a limited number of times ([below](#engine-and-killed)) |
| `busy` | `resource_exhausted` | tries later; not counted |
| `engine` | `unavailable` | pauses; not counted ([below](#engine-and-killed)) |
| `schema` | `invalid_argument` | a bug of the host |
| `reach` | `failed_precondition` | a bug of the host or of the wiring: the driver sends further than the call allows |
| `declined` | `failed_precondition` | the model or a filter would not answer; never with this build |
| `quota` | `resource_exhausted` | waits (`retry_after_ms`, when the service says) and slows down |
| `denied` | `permission_denied` | stops using this driver and tells a person |

A refusal holds no text, name or byte of the recording. Only the reason blames it: the code alone does not. An error with no reason (a cut connection, the caller's own deadline) blames nobody; a host still limits how often one recording may end so. `transcribe.Classify` sorts an error so.

`broken` is said only when the engine says that it cannot read the recording; a driver that asks a server says it only when the server has just read a known sample of the same container, and `Attempt.sample_read` says whether it took the sample. [`transcribe/openai`](../openai/README.md#the-file-and-the-sample) makes one exception, for MP4 and WebM, which many servers cannot read at all: when the server refuses the recording and the sample alike (400, 415), it says `broken`.

### `engine` and `killed`

| Reason | Code | What happened | What the host does |
| --- | --- | --- | --- |
| `engine` | `unavailable` | the driver's engine or model server cannot work now: not reached, loading (503), 502, 504, or a failed self-check | pauses the task, never counts it against an input, and tells a person when it lasts |
| `killed` | `aborted` | the request got there, or the driver was at work on it, and failed with nothing to say why: 500 or another unknown status, a connection that broke, an unreadable or oversized answer | sends a small sample that it knows is good. If that fails too, it was the server: nothing is counted. Else counts it against the recording and tries a limited number of times |

A power cut or a server stopped in the middle gives `killed` to an innocent recording, so the sample comes first. The next call after a server died answers `engine` when the server is not reached; behind a forwarder that accepts a connection and then closes it, it can stay `killed`, which is why the host sends the sample.

**A driver of an earlier release** answers `engine` for both: while a host has one, it counts `engine` for each recording too, with a high limit. **A host of an earlier release** of this port knows the word `killed` already.

**A host counts, for each recording, how often it ended in `slow`, and stops after a few:** it sets the recording aside and tells a person. A long recording whose header hides its length can make a server take long, and a host that waits for it without a limit sends it for ever.

## Where the recording goes

`Capabilities.data` says how far a driver sends a recording: its own machine, another machine of the host's owner, or a hosted service, with the destination and the regions as the driver's settings state them. `Source.allowed_reach` is the widest the host allows for this recording, and `allowed_regions`, when set, holds a hosted driver to them. A driver that stays on its machine takes a source that names no reach; one that leaves it refuses a source with no reach or a narrower one (`reach`), before the bytes.

## What a call cost

A driver that asks a model or a service puts `usage` on its answer and the price it was given in `Capabilities.price`. When the recording had left the driver, a refusal carries an `Attempt` detail with the engine and what was counted (`transcribe.AttemptOf`): the service may bill it. A speech server counts no tokens, so its `usage` is empty.

## Build and limits

`build` changes with the engine, its version, its model and the driver's own rules, not with the limits. The host keeps `build` **and** the limits with every text and every refusal. After `build` changes, it may make everything again. After a limit goes up, it redoes only the recordings with `input_cut`, `text_cut`, `bound`, `slow` or `killed`.

Limits are the driver's settings, set at its start; 0 means that a limit does not apply. `duration_ms` is the part of a recording that is read. `text_bytes` is always set, from 1 byte to 16 MiB. A host of a driver that keeps more than 1.9 MiB of text raises its client's read limit (`transcribe.ClientReadLimit`).

## Who made the text

Every answer names its engine: `name`, `version`, `model`, `service` (where it ran, as the driver's settings name it), `instructions`, and `generated`: a model wrote the text, so it can hold words that were not said.

## A host in Go

```go
client := transcribev1alpha1connect.NewTranscribeServiceClient(socket.Client(path), "http://transcribe", call.ClientOptions()...)
res, err := transcribe.Send(ctx, client, &transcribev1alpha1.Source{Size: size, MediaType: "audio/ogg"}, file)
var read *transcribe.ReadError
switch {
case errors.As(err, &read): // the host's own file: the call was cancelled
case err != nil:
	class, reason := transcribe.Classify(err)
}
```

Give the context a deadline that fits the driver's `wall_ms`.

## A driver in Go

`transcribe.Gate` holds the rules of the stream, the input limit, the reach and the places:

```go
gate, err := transcribe.NewGate([]string{"audio/ogg"}, limits) // transcribe.WithData for a driver that leaves its machine
// in the handler of Transcribe:
res, err := gate.Do(ctx, stream, func(src *transcribev1alpha1.Source) (transcribe.Job, error) {
	return newJob(src), nil // Write takes the bytes, Transcribe runs the engine, Close drops what is held
})
```

The driver supplies the `Job`; its wall time and the other limits of the engine; `Capabilities` with `build`, and the same engine and build on every answer; the text made fit with `model.Clean` and `transcribe.Cut`; its handler from `transcribe.NewHandler(driver, transcribe.Upload{})`; and its own isolation, when it reads hostile files itself. `Job.Transcribe` returns the answer or `transcribe.Refuse(reason)`, and `transcribe.RefuseSent(reason, attempt)` when the recording had left the driver.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
