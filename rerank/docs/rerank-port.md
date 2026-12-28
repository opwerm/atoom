# The rerank port

A question and candidate texts go in, a score for each candidate comes out, to order the hits of a search. A re-ranker reads the question beside one candidate, which is slower and more exact than comparing vectors. The contract is [`atoom.rerank.v1alpha1.RerankService`](../proto/atoom/rerank/v1alpha1/rerank.proto), the decision [record 0078](../../docs/decisions/0078-embed-and-rerank-are-two-ports.md). The contract is `v1alpha1`: it may change.

A driver keeps nothing between calls. **The host owns the candidates**: it takes them from its own search, cuts its long texts into parts, sorts the answer and guards the texts.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | engine, `build`, `score_check`, limits, where the texts go, price |
| `Rerank` | `question`, `candidates`, `allowed_reach` and `allowed_regions`; one score for each candidate, engine, `build`, usage |

`question`, at least one candidate and `allowed_reach` are required. **Score `i` belongs to candidate `i`.** The driver sorts nothing: the host does, and equal scores keep the host's own order.

## What a score means

**Its order within one answer, and nothing else.** Higher is nearer to the question. No range is promised: a host sets no threshold and compares no two answers.

A driver may split one call into several requests to its server. A re-ranker reads one pair at a time, so a candidate scores the same alone and among others, within a tolerance; the [kit](../conformance/README.md) holds a driver to it.

## One bad candidate

It is refused in its place and the others are scored.

| Refused | Means |
| --- | --- |
| `bound` | the pair is over `pair_bytes` or `pair_tokens`, or the server says it is too long. **The driver never cuts and never splits: the host does** |
| `broken` | empty |
| `declined`, `unfit`, `killed` | the model would not; no usable score; it failed with nothing to say why |

A candidate is refused `killed` only after the question with the candidate "a" still worked: if that fails too, it is the server, and the call fails. **A part of a ranking is none:** when the server stops half way, the whole call fails.

## Limits and places

| Limit | Over it |
| --- | --- |
| `candidates`, `call_bytes` of a call (the question and all candidates) | the call is `bound`, and nothing is done |
| `question_bytes` | the call is `bound`, and nothing is done |
| `pair_bytes`, `pair_tokens` of the question with one candidate (0 tokens: the driver cannot count) | the candidate is `bound` |
| `wall_ms` | `slow`, or `engine` when nothing was sent |
| `concurrency` calls | `busy` |

A question that leaves no room for any candidate refuses the call `bound`: the server counts it with each candidate, so before the first candidate is blamed, the question is tried with the candidate "a".

The port promises no speed. Re-ranking is slow on small hardware: a host measures how many candidates fit the time a person waits, and gives the call a deadline. When the host gives up, the driver closes its connection and sends no further request.

**Message sizes.** Calls are one message each way, held in memory. A request stays below 4 MiB on the binary wire (`call_bytes` is at most 3 MiB). A JSON request is held to the same 4 MiB as it is written, and escaping makes a text longer there: a host that speaks JSON sends smaller calls.

## The score check

A wrong model file or setting gives scores that look like any others. A server can even take an embedding model for a re-ranker and answer with no error. So a driver carries a few very plain questions, each with candidates of which one is beyond doubt the answer, and sends them to its server. The answer must score higher than every other candidate. Only the order is looked at: the check finds a wrong kind of model or a badly wrong setting, and does not tell a weaker model from a better one. A host measures that on its own questions.

A call is sent only after a pass that is still good, and checks first otherwise. A pass stops being good:

- after anything that may mean another server now answers: a request that is `engine`, `killed` or too slow, a candidate refused `killed`, an answer with the wrong number of scores;
- after `CheckEvery` (10 minutes unless set).

A call at work when that happens checks once more before it answers, and is refused if the check does not pass. **What is left:** a server replaced while no call fails is noticed after at most `CheckEvery`.

| `score_check` | Means |
| --- | --- |
| checked | the last check passed and no call failed since, however old the pass is |
| unchecked | no questions to check with, no check has passed yet, or a call failed since the last pass |
| failed | the server gave a wrong order, equal scores or a score that is not finite, or would not take the plain texts: **every call is `denied`** until a check passes, which the driver tries at each call. Waiting repairs nothing: tell a person, count nothing against a text |

The log has one line when a check fails or cannot run, and no more while the reason stays the same.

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

No refusal and no log holds a question, a candidate or a message of the server. When the request left the driver for the model, the error has an `Attempt` detail (`rerank.AttemptOf`): the service may bill it. `rerank.Classify` sorts an error, and the word of a refused candidate too.

A candidate may be written to score high. A score is a hint for order, never a permission or a proof.

## A driver in Go

```go
svc, err := rerank.New(rerank.Config{
	Backend: backend, // asks the server: each pair scored alone, cutting off in the server
	Engine:  engine, Build: build, Data: flow,
	Checks:  checks, // plain questions, each with the candidate that must score highest
})
path, handler := svc.Handler()
```

The service holds the request, the reach, the limits, the places, the check and the form of the scores. A backend whose server counts the tokens of a pair is also a `TokenCounter`. The errors of a backend are made with `model.Refuse`.

## Conformance

[The kit](../conformance/README.md) holds a driver to these rules.
