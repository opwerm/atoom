# 0078. Embed and rerank are two ports

Status: accepted (to be confirmed by the owner); proposed 2026-12-26. Built: the two reasons of section 7, the port `embed` and its driver [`embed/openai`](../../embed/openai/README.md), released from v0.33.0, and the port `rerank` and its driver [`rerank/openai`](../../rerank/openai/README.md), released from v0.36.0; pictures as input came with [0088](0088-a-picture-is-an-input-of-embed.md). Still open: word weights beside the vectors and a second shape of rerank server, both design only, and what the section "To be tried" lists. It adds to [0071](0071-ai-is-a-port-for-each-task.md) and, in [section 7](#7-reasons-of-refusal-in-every-ai-port), changes the outcomes of the AI ports of 0071 and [0074](0074-voice-is-a-port-of-its-own.md).

## Context

A search by meaning needs two things from a model. It turns a text into a vector, so that texts that mean the same are near. And it can read a question beside a few candidate texts and score each, which is slower and more exact.

The first consumer keeps its own vectors, cuts its long texts into parts of some hundred words itself, and runs models at home only. A person waits for a question; many documents are embedded in the background. The models run on small hardware, where a model server may be loading a model for a while.

The first models: [BGE-M3](https://huggingface.co/BAAI/bge-m3) (MIT; 1,024 numbers; up to 8,192 tokens; over 100 languages; no prefix for questions) and the re-ranker [bge-reranker-v2-m3](https://huggingface.co/BAAI/bge-reranker-v2-m3) (Apache-2.0; reads a question and one text together).

## 1. Two ports

**`embed` and `rerank` are two ports,** each a task of its own as 0071 asks.

| Way | Pro | Contra |
| --- | --- | --- |
| two ports, `atoom.embed.v1alpha1` and `atoom.rerank.v1alpha1` | two answers of different shape, two models, two servers; a host can re-rank the hits of a word search with no vectors at all | two contracts, two kits |
| one port "meaning" | one thing to wire | a driver that has one model must refuse half the calls |
| re-rank inside [`search`](0067-search-is-a-port-of-its-own-beside-index.md) | one call for the host | `search` keeps no text and orders by time only: it has nothing to score |

Both have two calls: `Capabilities`, and `Embed` or `Rerank`. Each is one message out and one back: texts are small, so there is no stream. The first drivers are `embed/openai` and `rerank/openai`, for a server at home. Reach, price, usage and the `Engine` block are as in the other AI ports, so a hosted driver can follow without a change of the contract. Everything is off until a host runs a driver; the model is a setting; no driver falls back to another.

## 2. Who keeps the vectors

**The host.** A driver keeps nothing between calls.

| Way | Pro | Contra |
| --- | --- | --- |
| the host, in its database (PostgreSQL has [pgvector](https://github.com/pgvector/pgvector)) | the host's filters, grants, removal and backup already hold; a small build | each host writes its own query |
| `search` keeps and searches vectors | one engine for words and meaning | three database drivers to extend, where only one database has pgvector; a new order "by nearness"; a second copy of who may see what |

Joining the hits of words and of meaning is the host's too. No rule is chosen here: a rule that looks safe can do worse than vectors alone, so a host measures its rule on its own questions. `search` does not change. If two hosts write the same query, a later record can move it into atoom.

## 3. The contract of embed

```proto
message EmbedRequest {
  repeated string texts = 1;
  Role role = 2;                        // QUESTION or DOCUMENT; required
  Reach allowed_reach = 3;              // required
  repeated string allowed_regions = 4;  // hosted only
}
message EmbedResponse {
  repeated Item items = 1;              // one for each text, in the order of the request
  string space = 2;                     // which vectors may be compared (section 4)
  uint32 dimensions = 3;
  Engine engine = 4;                    // name, version, model, service
  string build = 5;
  Usage usage = 6;
}
message Item {
  oneof result {
    Vector vector = 1;                  // repeated float values
    string refused = 2;                 // bound, broken, declined, unfit or killed
  }
}
```

| Point | Rule |
| --- | --- |
| order | item `i` belongs to text `i`. There is no id |
| one bad text | it is refused in its item; the others have vectors |
| too long | `bound` for that text. **The driver never cuts and never splits: the host does.** A part of its own text has a place that only the host knows |
| empty | `broken` for that text |
| role | one for the whole call. The driver adds the prefix the model wants for it, from its table of models; a file replaces the table, as with instructions (0071). BGE-M3 wants none |
| numbers | `float`, 4 bytes each on the binary wire. 1,024 numbers are 4 KiB. No half or byte form: what may be lost is the host's choice, made when it stores |
| normalised | always to length 1, by the driver, so that the inner product is the cosine. A zero or not finite vector is `unfit` |
| dimensions | the model's own, in `Capabilities` and in every answer. No field asks for a shorter one; a model that can be cut is a setting of the driver, and another space |
| limits | `Capabilities` gives texts in a call, `text_bytes` and `text_tokens` of one text (0 tokens: the driver cannot count), bytes of a call, wall time. Over the limit of a whole call is `bound` and nothing is done |
| another input later | such as a picture: a new field for typed inputs, one of it and `texts` set, or a new call that streams the bytes; items keep the order. An earlier driver sees no text and refuses `schema`. Not designed here |

**Dense only.** BGE-M3 also gives a weight for each word ([model card](https://huggingface.co/BAAI/bge-m3), through its own Python library). llama.cpp has not merged that ([issue 25109](https://github.com/ggml-org/llama.cpp/issues/25109), open), and no other server read here documents it for BGE-M3. A host has its word search already. A field for word weights can be added later without a break.

### A text that is too long must not be cut in silence

Some servers cut: in Text Embeddings Inference `--auto-truncate` is on by default, and Infinity has the same ([TEI](https://github.com/huggingface/text-embeddings-inference), [Infinity](https://github.com/michaelfeil/infinity)). A cut text gives a good-looking vector of half the text. So:

- the server is started with cutting off, and the driver's page says how;
- the driver checks `text_bytes`, and where the server can count tokens (llama.cpp has `/tokenize`), the tokens too;
- the kit sends two texts that differ only past the limit: each is refused, or their vectors differ.

### A question goes before the bulk work

The llama.cpp server handles waiting tasks first come, first served, with no priority, and posts the texts of one request as tasks in one go ([server-queue.cpp](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/server-queue.cpp)). A question behind a large request waits for all of it.

So **the driver sends documents in small pieces, one piece at a time, and keeps places of its own for questions.** `role` says which is which, and a question waits for one piece at most, at the cost of a little throughput. A priority field would not help, since the server has no priority; two driver instances would not know of each other. The piece size is a setting (`server_batch`, small by default). Documents have `concurrency` places, questions `question_concurrency`; over either is `busy`. `Rerank` is always a question. A rerank server of its own shares only the hardware with the bulk work, and one piece is the most that runs beside it.

### Failures inside a call

A piece that the server refuses or fails on is sent once more, one text at a time, to find the bad one: at most one more request for each text, each counted in the usage. If the server is gone by then, the whole call is refused `killed`, and a host sends those texts one by one ([after a sample](#7-reasons-of-refusal-in-every-ai-port)). If the server is away from the start, the whole call is `engine`.

A server that dies half way must not give a partial result. So before a text that was sent alone is refused `killed`, the driver sends a request that is known to be good (the text "a"): **one more request for each killed text,** counted too. If it succeeds, the text is at fault and the call goes on. If it fails, the whole call fails at once, with that request's reason where it says more than `killed` or `engine`, and else `killed`. The same holds when the count of tokens of a text fails: the text "a" is counted before the text is refused.

A status 501 of these endpoints (llama.cpp asked for embeddings without `--embeddings`, or to re-rank with a server that embeds) is a wrong setting: `denied`, as a 404 is.

A vector with another number of values than the dimensions refuses the whole call `denied`: the model or a setting is wrong, waiting repairs nothing, and no text is to blame. An entry with no vector at all makes the answer unreadable (`killed`); a vector that is null, empty, not finite or all zero is `unfit` for its text. The same holds for a score.

## 4. Spaces: which vectors may be compared

**Vectors of two models mean nothing to each other.** The numbers have the same length and type, and a search over a mix returns wrong hits with no error.

So every answer has a **`space`**, a short name such as `emb1-9c41…`, apart from `build`:

| Changes the `space` | Does not change it |
| --- | --- |
| the model or its revision | the server program or its version |
| the pooling, the normalising | the machine, CPU or GPU |
| the dimensions | a quantisation of the same weights, **when it passes the check below** |
| a prefix of a role | limits, batch size, address, places |
| | the re-ranker |

`build` changes with all that changes the space and also with the server, its version, the quantisation and the driver's own rules, as in the other ports.

### The name never changes by an upgrade

A first pass over a large archive takes many hours, so **no release of atoom may rename the space of the same model and settings.** The name is `emb1-` and the first 16 hex digits of the SHA-256 of seven fields, each written as its length in bytes, `:`, and its UTF-8 bytes, in this order: model, revision, pooling, dimensions (decimal), normalising (`l2`), prefix of a question, prefix of a document.

For a model in the driver's table the values are those of its entry, which is never edited (a new revision is a new entry); for another model, the installer's settings; prefixes from a file are the file's. **Not among them: atoom's version, the driver's rules, `build`, the server and its version, the quantisation, the machine, limits, address, reference vectors and threshold.**

A test pins the name of every listed model, first BGE-M3; a change of it breaks the build. A real need to change the form gets a new prefix, `emb2-`, for models listed from then on. A model already named keeps its `emb1-` name, and a model from settings stays on `emb1-` unless a setting says otherwise.

**The rules of a host:**

1. It keeps `space` with its vectors (a column, or a table for each space, since an index has one dimension), and `build` and the hash of the input with each.
2. It compares a question with vectors of the same `space` only. Another `space` in the answer to a question means: do not search by meaning, and say so.
3. At a change of model it fills a **second space beside the first**: a second driver instance embeds the documents, and the questions of the old space still go to the old one. A person switches; then the old vectors are dropped. Both take room for that time.

**The space is a claim, and the driver checks it.** A driver cannot see how a server pools. llama.cpp takes `--pooling none|mean|cls|last|rank`, and BGE-M3 wants `cls` ([pooling config](https://huggingface.co/BAAI/bge-m3/raw/main/1_Pooling/config.json)); with a wrong one the answers look fine. So for each model in its table the driver carries a few fixed texts and their vectors from the model's reference library. When the server first answers, after it may have been away, and when the last pass is older than a setting (10 minutes by default), the driver embeds them and compares (cosine at least 0.99 for each text; measured 2026-12-26 with BGE-M3 on an x86-64 CPU over its four texts: the lowest cosine of a right setting is 0.9988; of a wrong setting the lowest cosine over the four texts is at most 0.939, though a single text of a wrong model reached 0.955). "May have been away" is wide: a request that is `engine`, `killed` or too slow, an item refused `killed`, an answer with the wrong number of items. A call at work when that happens checks once more before it answers. So a server replaced while no call fails is noticed after at most that setting. A server that refuses the reference texts fails the check. The same check is what lets two machines, or two quantisations, be one space. For a model that is not in the table the installer gives such a file.

`Capabilities.space_check` says **checked** (the last check passed and no call failed since), **unchecked** (no reference file, no pass yet, or a call failed since) or **failed**. After a failed check every call is refused `denied`, not `engine`: waiting repairs nothing, and `denied` says "stop and tell a person, count nothing against the input". The word was made for a refused account, so the log and `Capabilities` say which it is. While failed, the driver checks again at each call, so a repaired server needs no restart of the driver.

Not taken: a name written by the installer (a forgotten change mixes two spaces); a digest of the model file (the driver cannot see it, and each quantisation would be a space).

## 5. The contract of rerank

```proto
message RerankRequest {
  string question = 1;
  repeated string candidates = 2;
  Reach allowed_reach = 3;
  repeated string allowed_regions = 4;
}
message RerankResponse {
  repeated Score scores = 1;  // one for each candidate, in the order of the request
  Engine engine = 2;
  string build = 3;
  Usage usage = 4;
}
message Score {
  oneof result {
    float score = 1;          // higher is nearer to the question
    string refused = 2;       // bound, broken, declined, unfit or killed
  }
}
```

| Point | Rule |
| --- | --- |
| what a score means | **its order within one answer, and nothing else.** No range is promised: a host sets no threshold and compares no two answers |
| sorting and ties | the host sorts. Equal scores keep the host's own order |
| limits | `Capabilities` gives `candidates` (default 50; more is `bound`) and `pair_bytes` and `pair_tokens` of a question with one candidate (0 tokens: the driver cannot count) |
| too long | a candidate is refused `bound` and the others are scored; a question that is too long refuses the call. Nothing is cut |
| partial answers | only for a candidate that is itself at fault. If the server stops half way, the whole call fails: half a ranking is none. As [with embed](#failures-inside-a-call), the question with the candidate "a" is sent before a candidate is refused `killed` |
| a question that is too long | the server counts it with each candidate. So when the first candidate is `bound` and nothing has succeeded yet, the question is tried once with the candidate "a": if that fails too, the call is refused |
| cancel and time | the host's deadline is the limit. The driver closes its connection and sends no further piece |

**The driver may split one call** into several requests to the server, so that they fit the server's batch. That is safe within one answer only if each pair is scored alone. A cross-encoder reads one pair at a time, and no normalising across documents was found in llama.cpp, TEI or vLLM. The kit holds a driver to it: a candidate scored alone and among others gets the same score, within a tolerance.

**The driver checks the re-ranker too.** A wrong model file or setting gives scores that look like any others. So the driver carries a few very plain questions, each with candidates of which one is beyond doubt the answer, and sends them when the server first answers and after it was away. A wrong order, equal scores or a score that is not finite is a failed check: every call is refused `denied` and checked again, as with [the space](#4-spaces-which-vectors-may-be-compared), and `Capabilities.score_check` says checked, unchecked or failed. Only the order is looked at, since no range is promised. The check finds a wrong kind of model or a badly wrong setting; it does not tell a weaker model from a better one, which a host measures on its own questions.

The port promises no speed. Re-ranking is by far the slower of the two on small hardware; a host measures how many candidates fit the time a person waits.

## 6. Model servers

Read on 2026-12-26; "not stated" means the pages read do not say.

| Server | Embeddings | Re-rank | arm64 with a Jetson GPU | Licence |
| --- | --- | --- | --- | --- |
| [llama.cpp server](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) | `/v1/embeddings` | `/v1/rerank`, with `documents` or `texts` | builds from source; Jetson not named | MIT |
| [Text Embeddings Inference](https://huggingface.co/docs/text-embeddings-inference/en/supported_models) | `/v1/embeddings` | `/rerank`, with `texts` | arm64 images for CPU and for one newer NVIDIA chip; Jetson not named | Apache-2.0 |
| [vLLM](https://docs.vllm.ai/en/latest/models/pooling_models/scoring/) | `/v1/embeddings` | `/v1/rerank`, with `documents` | arm64 images; Jetson not named | not read |
| [Infinity](https://github.com/michaelfeil/infinity) | `/v1/embeddings` | `/rerank` | not stated | its version 3 has a restricted licence of its own |

- All four share `/v1/embeddings`. llama.cpp and vLLM also share `/v1/rerank` with `query` and `documents`, and an answer of `index` and `relevance_score`. **The drivers speak these two shapes.** TEI's rerank shape is a later setting. OpenAI itself has no rerank call; `openai` in the name says the family of servers.
- **llama.cpp is the first one to build for and to test.** One process is said to serve embeddings only (`--embedding`) or re-ranking (`--reranking`), so two models mean two servers, or its router mode: to be tried.
- llama.cpp traps with BGE-M3: set `--pooling cls` and do not trust a default; `--embd-normalize` is L2 by default; a re-ranked pair must fit `--ubatch-size`, 512 by default. **The page of `rerank/openai` tells the installer to raise it:** a part of a few hundred tokens with a question passes 512 easily in some languages.
- While loading, `/health` answers 503. What the other endpoints answer then is not stated.
- Its README calls the rerank score a probability from 0 to 1; a reading of the code suggests the raw number. The contract does not depend on it.

## 7. Reasons of refusal, in every AI port

Today `engine` means two things: the server is away or loading, and something inside the driver failed that nothing explains, which one input can cause every time. A host must pause for the first and count the second against the input. It cannot. So they become two words.

| Reason | Code | Means | What a host does |
| --- | --- | --- | --- |
| `engine` | `unavailable` | the model server cannot work now: not reached, loading (503), 502, 504, a driver's own engine that fails its self-test | **pauses the task**, never counts it against an input, tells a person when it lasts |
| `killed` | `aborted` | the request got there, or the driver was at work on it, and failed with nothing to say why: 500, a connection that broke after sending, an unreadable or oversized answer, a status or ending that is not known | checks the server with a sample, then counts it against the input and tries a limited number of times |

**The trap:** a power cut or a stopped server in the middle of a call gives `killed` to an innocent input. So **before a host counts a `killed`, it sends a small sample that it knows is good.** If the sample fails too, it was the server: nothing is counted, and the host pauses. The next call after a server died answers `engine` when the server is not reached; behind a forwarder that accepts a connection and then closes it, it can stay `killed`, which is why the host sends the sample.

A token file that cannot be read, or holds no token, sends nothing and waiting does not repair it: it is `denied`. A token source in code that fails may be a service that is away: `engine`. A deadline that passes before anything of the call was sent to the server is `engine` too, not `slow`; once one request of the call was sent, it is `slow`. A picture that takes the whole time to prepare is the driver's own work on it, and is `slow`. A panic is a bug in the driver and gets no reason: a host sorts it as `Unexplained` and limits it. The kits speak only the contract and cannot order a server to fail: the cases of this section are tests of the drivers and of `model/openai`, against the stand-in.

It holds for `describe`, `convert`, `transcribe`, `embed` and `rerank`. `convert` and `transcribe` have `killed` already, with this meaning; `describe`, `model` and the two new ports take it.

**`killed` is reused,** so that hosts of `convert` and `transcribe` of earlier releases already act rightly, though the word sounds like a stopped process. `engine` then means only "away or loading". A new word for the outage was not taken: an earlier host would not know it, and could count an outage against its inputs.

**An earlier host and a word it does not know:** `model.Classify`, `describe.Classify`, `convert.Classify` and `transcribe.Classify` all sort it as `Unexplained`, which blames nobody, and a host limits how often one input may end so. So nothing breaks: an earlier `describe` host reads `killed` so. An earlier driver keeps sending `engine` for both, so until a host's drivers are new it keeps counting `engine` for each input, with a high limit.

**The disagreement:** `model.Classify` says `engine` is "never counted", and the pages of `describe`, `convert` and `transcribe` say that a host counts it. The pages were right while one word had both meanings. With two words the code is right, and the pages change with the drivers. `slow` stays counted.

## 8. Tests

Each port has a kit with a stand-in server: order, per-text refusals, pieces sent one at a time, a question that passes bulk work, each status to its reason, loading, a failed space check (`denied`, `failed`), limits, reach, no text in a refusal.

With a real driver and model the kit checks the wiring, not the quality:

| Property | How |
| --- | --- |
| same text, same vector | twice: cosine at least 0.99, since a compressed model does not repeat itself exactly (measured: 0.9998 with 8 bits, 0.995 with a very strong compression) |
| alone as in a batch; order kept | the same texts shuffled, the same tolerance |
| right form | `dimensions` numbers, finite, length 1 |
| near is nearer | a few very plain triples: a sentence, the same said otherwise, one on another subject |
| rerank order | the same plain triples; a shuffle of candidates gives the same scores; alone as among others |
| nothing cut | two long texts, just under the limit, that differ in their last word |

## 9. Security

- Texts and questions are private. No log and no refusal holds one, a part of one, a vector or a score beside a text. A driver passes on no message of a server, which may repeat the input.
- **A vector gives back much of its text.** A host keeps, guards, backs up and removes vectors as it does the text.
- Reach is as in the other ports: a driver has no default for it, follows no redirect and takes no proxy.
- A candidate may be written to score high. A score is a hint for order, never a permission or a proof.
- A model server logs what its settings say: the installer turns off logging of inputs.

## Building it

Each step is a pull request that stands alone.

| Step | What | Lines, about | Files, about |
| --- | --- | --- | --- |
| 1 | the two reasons in `model`, `describe`, `convert`, `transcribe`, their clients, pages and kits | 500 | 20 |
| 2 | `model/openai`: embeddings and rerank; the stand-in | 900 | 6 |
| 3 | port `embed`: proto, library, kit, page | 1,500 | 15 |
| 4 | `embed/openai` with its program, the space check, release row | 1,300 | 10 |
| 5 | port `rerank`: proto, library, kit, page | 1,100 | 15 |
| 6 | `rerank/openai` with its program and release row | 800 | 9 |

About 6,000 lines written by hand with their tests, and the generated stubs.

## To be tried

Answered for `embed` on 2026-12-26, with llama.cpp b13721 and BGE-M3 on an x86-64 CPU ([the driver's page](../../embed/openai/README.md)): `/v1/embeddings` and `/tokenize` answer 503 while the model loads; a text over the batch is a 400 with a fixed message, not a 500; a piece at a time keeps a question short, at little cost in throughput.

- llama.cpp: both models on one machine, in two processes or in router mode; what `/v1/rerank` answers while loading and for a pair that is too long; the largest pair with the chosen batch sizes.
- The vectors of the server against the reference library on a GPU and on ARM; the threshold holds only for what was measured.
- That the score of a pair is the same alone and in a request.

## Roads not taken

| Road | Why not |
| --- | --- |
| The driver splits a long text and joins or returns several vectors | the host must know where each part is; one mean vector finds nothing well |
| The driver cuts and marks it | a part of the text would be silently unfindable for a host that does not read the mark |
| A call of one text | a request for every part; the server batches better |
| A task id or a queue in the driver | the host owns the queue ([0071](0071-ai-is-a-port-for-each-task.md)) |
| A general `ask` port over the same library | programs would depend on a model again (0071) |
