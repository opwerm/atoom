# The embed port

Texts go in, a vector for each comes out, for a search by meaning. A driver may also take pictures into the same space. The contract is [`atoom.embed.v1alpha1.EmbedService`](../proto/atoom/embed/v1alpha1/embed.proto), the decisions are [record 0078](../../docs/decisions/0078-embed-and-rerank-are-two-ports.md) and [record 0088](../../docs/decisions/0088-a-picture-is-an-input-of-embed.md). The contract is `v1alpha1`: it may change.

A driver keeps nothing between calls. **The host keeps the vectors**, cuts its long texts into parts, owns the queue and the search, and guards a vector as it guards the text: a vector gives back much of its text.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | engine, `build`, `space`, `dimensions`, `space_check`, limits, where the texts go, price |
| `Embed` | `texts`, their `role` (question or document), `allowed_reach` and `allowed_regions`; one item for each text, the `space`, `dimensions`, engine, `build`, usage |
| `EmbedPicture` | a stream: the source (size, media type, `allowed_reach`, `allowed_regions`), then the bytes in chunks; one item, and the same as `Embed` beside it, with `shrunk` |

`role` and `allowed_reach` are required, and so is at least one text. **Item `i` belongs to text `i`.** A vector has `dimensions` finite values and length 1, so the inner product is the cosine. The driver adds the prefix the model wants for the role.

## Pictures

A driver that takes pictures says so: `Capabilities.picture_types` is not empty. A driver that takes none answers `EmbedPicture` with `unimplemented`. So does a driver that is older than this call.

- **The space is the one of the texts.** Compare the vector of a question with vectors of texts and of pictures. Keep apart what a vector was made of: the cosines of the two kinds need not lie in the same range, so one threshold does not fit both. Ranking by place in each list avoids the question.
- **One picture for each call.** A picture does not fit one message of 4 MiB, and takes far longer than a text. A host that wants more at once makes more calls.
- **A picture is a document.** It takes a place of `concurrency`, never one of `question_concurrency`. It has no role and gets no prefix.
- **The driver prepares it** ([`model/picture`](../../model/README.md)): it checks the bytes, turns the picture upright, takes the metadata off and makes it smaller. The longest side it sends is `send_pixels_side`, 1,024 unless set. What it did is in `shrunk`. The side is part of `build`, since the vector changes a little with it.
- `embed.SendPicture` sends one picture from a reader, for a host in Go.

| The picture | What the host gets |
| --- | --- |
| is not a JPEG or PNG, or is damaged | the item is `broken` |
| is under 16 pixels in width or height | the item is `broken`: a model gives a vector for one pixel too, and it means nothing |
| has over `picture_pixels` | the item is `bound` |
| has over `picture_bytes` | the call is `bound`, before a byte of it is taken |
| has a media type that is not in `picture_types`, a size of 0, or bytes that do not match `size` | the call is `schema` |
| is refused by the model | the item says so, as for a text |

## One bad text

It is refused in its item and the others have vectors.

| Item | Means |
| --- | --- |
| `bound` | over `text_bytes` or `text_tokens`. **The driver never cuts and never splits: the host does** |
| `broken` | empty |
| `declined`, `unfit`, `killed` | the model would not; no usable vector; it failed with nothing to say why |

A text the server's tokenizer fails on is refused `killed` in its item only after the text "a" was counted: if that fails too, it is the tokenizer, and the call fails.

## Limits and places

| Limit | Over it |
| --- | --- |
| `texts`, `call_bytes` of a call | the call is `bound`, and nothing is done |
| `text_bytes`, `text_tokens` of one text (0 tokens: the driver cannot count) | the item is `bound` |
| `wall_ms` | `slow`, or `engine` when nothing was sent |
| `concurrency` calls with documents or pictures, `question_concurrency` with questions | `busy` |
| `picture_bytes`, `picture_pixels` of one picture | see [pictures](#pictures) |

A question has places of its own, and the driver sends documents to its server in small pieces, one at a time, so a question waits behind one piece at most.

**Message sizes.** Calls are one message each way, held in memory. A request and an answer stay below 4 MiB on the binary wire (`call_bytes` is at most 3 MiB, and the vectors of a call fit 3 MiB): a host allows 4 MiB. In JSON a number takes more: a host that speaks JSON allows 16 MiB. A request over 4 MiB is `resource_exhausted` with no reason. A JSON request is held to the same 4 MiB as it is written, and escaping makes a text longer there, so a call within `call_bytes` can be over it: a host that speaks JSON sends smaller calls.

## Spaces

**Vectors of two models mean nothing to each other,** and a mix gives wrong hits with no error. So every answer has a `space`, `emb1-` and 16 hex digits, made of the model, its revision, the pooling, the dimensions, the normalising and the two prefixes. No release renames the space of the same model and settings.

A host keeps `space` with its vectors, and `build` and the hash of the input with each. It compares a question with vectors of the same `space` only; another `space` in the answer to a question means: do not search by meaning, and say so. At a change of model it fills a second space beside the first, then switches.

The driver checks the claim: it embeds a few fixed texts and compares them with the vectors of the model's reference library. A call is sent only after a pass that is still good, and checks first otherwise. A pass stops being good:

- after anything that may mean another server now answers: a request that is `engine`, `killed` or too slow, an item refused `killed`, an answer with the wrong number of items;
- after `CheckEvery` (10 minutes unless set).

A call at work when that happens checks once more before it answers, and is refused if the check does not pass. **What is left:** a server replaced while no call fails is noticed after at most `CheckEvery`.

| `space_check` | Means |
| --- | --- |
| checked | the last check passed and no call failed since, however old the pass is |
| unchecked | no reference vectors, no check has passed yet, or a call failed since the last pass |
| failed | the server gave other vectors, or would not take the reference texts: **every call is `denied`** until a check passes, which the driver tries at each call. Waiting repairs nothing: tell a person, count nothing against a text |

A vector of another length than `dimensions` is a wrong model, not a bad text: the call is `denied`. With no reference vectors only that call is denied, since nothing could check the server again. The log has one line when a check fails or cannot run, and no more while the reason stays the same.

### Checking ahead

A call that comes after the pass is older than `CheckEvery` runs the check in front of itself and waits for it. A host whose calls are further apart than that pays it nearly every time. `Service.Renew(ctx)` renews the pass before it runs out, so that a call does not wait for the check while a pass is good. **Calls still wait** at the start, after a failed check and, for pictures, for the picture check. It checks once at the start, then when three quarters of `CheckEvery` have passed since the last pass, and runs until its context ends. It looks at the pass once a minute (or once a `CheckEvery`, when that is shorter, and never more often than once a second), so a pass lost by a failed call is renewed within that time.

After a check that failed or could not run, the pause to the next try starts there and doubles up to `CheckEvery`, and it is not shorter than a `Retry-After` of the server. The first pass, also one of a call, brings it back.

It is **off unless the host asks for it**: `New` starts nothing, a host runs `Renew` beside its server and waits for it at stop, and the program of the driver does so with `--check-ahead`. Two reasons:

- It sends the reference texts **while nobody calls**. A hosted server may bill that, and the usage is in no answer.
- A process that is frozen between calls, such as one on AWS Lambda, has no timer to rely on. There the check in front of a call is what holds: leave it off.

What holds of a check holds of a renewal:

- No call waits for a renewal. It goes through on a pass that is still good, also while a renewal is at work. One that needs a check of its own, at the start, after a failed check or a lost pass, stops the renewal and checks for itself, as with no renewal.
- A renewal that finds a wrong server makes **every call `denied` at once**, one at work too, until a check passes.
- A renewal does not give back a pass that a failed call lost while it ran, nor undo a failure found while it ran.
- A renewal that cannot run never makes a pass last longer than `CheckEvery`.
- It takes none of the places of the calls, so the server can have one request more than they allow. One check runs at a time, bounded by `wall_ms`. A server with a limit of its own that is as tight as the places can then answer `quota` to a call.

Only the check of the texts is renewed. **The picture check is not**: it runs in front of a call with a picture, as without `--check-ahead`, since it is long on a server with no GPU and serves document work.

With the default `CheckEvery` of 10 minutes and nobody calling:

| The server | A day |
| --- | --- |
| healthy | 192 checks a day, each of one request with the card `bge-m3` and two with `embeddinggemma-2` |
| away or wrong | about 150 tries, after pauses of 1, 2, 4, 8 and then 10 minutes. A try at a server that is away is one request, at a wrong one at most a whole check |

Each renewal that passes has a line in the log, `embed: the space check passed ahead of time`. A check that could not run or failed has one line for each reason, as in front of a call. The client of the model server writes its own line for each try, `model: an embedding`.

### The picture check

The part of a model that reads pictures is often a file of its own. So pictures have a check of their own, `picture_check`, with fixed pictures and their vectors. The pictures are sent as they are, never shrunk or written again. A check of texts runs before a check of pictures.

- A failed picture check denies **pictures only**. A failed check of the texts denies both.
- With no reference pictures `picture_check` stays `unchecked`.
- Both checks run again after anything that may mean another server now answers.
- A server that reads no pictures is `denied` for pictures. Its texts work.

## Outcomes of a call

| Reason | Code | What the host does |
| --- | --- | --- |
| `bound` | `failed_precondition` | sends less |
| `declined` | `failed_precondition` | never with this build |
| `unfit` | `aborted` | tries a limited number of times |
| `slow` | `deadline_exceeded` | tries a limited number of times |
| `quota` | `resource_exhausted` | waits (`Attempt.retry_after_ms`) and slows down |
| `busy` | `resource_exhausted` | tries later; not counted |
| `denied` | `permission_denied` | stops using the driver and tells a person |
| `engine` | `unavailable` | the server cannot work now (not reached, loading): pauses, counts nothing |
| `killed` | `aborted` | sends a small sample it knows is good; if that fails too, it was the server. Else counts it and tries a limited number of times |
| `reach`, `schema` | `failed_precondition`, `invalid_argument` | a bug of the host, or of its wiring |

No refusal and no log holds a text, a picture, a vector or a message of the server. When the request left the driver for the model, the error has an `Attempt` detail (`embed.AttemptOf`): the service may bill it. `embed.Classify` sorts an error, and the word of a refused item too.

## Build

`build` changes with all that changes the space, and also with the server, its version, the quantisation and the driver's own rules.

## A driver in Go

```go
svc, err := embed.New(embed.Config{
	Backend: backend, // asks the server: texts in small pieces, cutting off in the server
	Model:   embed.Model{Name: name, Revision: rev, Pooling: "cls", Dimensions: 1024},
	Engine:  engine, Build: build, Data: flow,
	Reference: reference, // the model's fixed texts and vectors
})
path, handler := svc.Handler()
```

The service holds the request, the reach, the limits, the places, the space and its checks, the preparation of a picture and the form of the vectors. A backend whose server counts tokens is also a `TokenCounter`. A backend whose server takes pictures is also a `PictureBackend`; its reference pictures are `Config.PictureReference`. The errors of a backend are made with `model.Refuse`.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
