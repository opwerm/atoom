# The embed port

Texts go in, a vector for each comes out, for a search by meaning. The contract is [`atoom.embed.v1alpha1.EmbedService`](../proto/atoom/embed/v1alpha1/embed.proto), the decision [record 0078](../../docs/decisions/0078-embed-and-rerank-are-two-ports.md). The contract is `v1alpha1`: it may change.

A driver keeps nothing between calls. **The host keeps the vectors**, cuts its long texts into parts, owns the queue and the search, and guards a vector as it guards the text: a vector gives back much of its text.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | engine, `build`, `space`, `dimensions`, `space_check`, limits, where the texts go, price |
| `Embed` | `texts`, their `role` (question or document), `allowed_reach` and `allowed_regions`; one item for each text, the `space`, `dimensions`, engine, `build`, usage |

`role` and `allowed_reach` are required, and so is at least one text. **Item `i` belongs to text `i`.** A vector has `dimensions` finite values and length 1, so the inner product is the cosine. The driver adds the prefix the model wants for the role.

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
| `concurrency` calls with documents, `question_concurrency` with questions | `busy` |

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

No refusal and no log holds a text, a vector or a message of the server. When the request left the driver for the model, the error has an `Attempt` detail (`embed.AttemptOf`): the service may bill it. `embed.Classify` sorts an error, and the word of a refused item too.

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

The service holds the request, the reach, the limits, the places, the space and its check, and the form of the vectors. A backend whose server counts tokens is also a `TokenCounter`. The errors of a backend are made with `model.Refuse`.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
