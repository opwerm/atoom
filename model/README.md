# model

What the drivers of AI tasks share when they ask a language or vision model ([record 0071](../docs/decisions/0071-ai-is-a-port-for-each-task.md)). It is a library and no port: it has no contract of its own, no program and no image. A program never asks "a model". It asks a task, and the driver of the task holds the model, the instructions, the form of the answer and the checks. The drivers that use it are `describe/openai`, `embed/openai`, `rerank/openai`, `convert/scan-openai`, `convert/scan-blocks` and `transcribe/openai` (the last for its client); the port `transcribe` uses its bounds of the upload and its classes of reasons, and the ports `embed` and `rerank` also its gate.

| Package | What it has |
| --- | --- |
| `atoom.id/model` | `Task` and `Result`; `Gate` and `Do`, which hold the reach of the data, the limits and the places for calls at once; `ParseSchema`, `Answer`, `Clean`; `Refuse` and `Classify`; `SetCost`; the walls of an upload (`ReadMaxBytes`, `LimitUpload`, `SendChunks`) |
| `atoom.id/model/picture` | a picture is judged by its own bytes, and made smaller |
| `atoom.id/model/openai` | the client of a server with the OpenAI shape (llama.cpp, vLLM), `Speech` for its transcripts (a Whisper server), and `Embedder` (which also counts tokens at llama.cpp's `/tokenize`) and `Reranker` for vectors and scores of texts ([record 0078](../docs/decisions/0078-embed-and-rerank-are-two-ports.md)); `PictureEmbedder` for the vector of a picture, in llama.cpp's own form ([record 0088](../docs/decisions/0088-a-picture-is-an-input-of-embed.md)) |
| `atoom.id/model/modeltest` | a stand-in for such a server, for tests |

## The rules

- **One call is one question to one model.** No retry: a driver that states a small fixed number of requests counts each in the usage.
- **How far the data may go is the caller's word** (`Task.AllowedReach`, `AllowedRegions`): this machine, this network, or a hosted service. A driver that would send it farther is refused before it reads a picture.
- **What is bounded:** the bytes of text, the pictures, their bytes and pixels, the tokens and bytes of the answer, the time and the calls at once. A hostile picture is refused by its header, before it is decoded.
- **The answer is checked** against the schema of the task, and its control characters, those that turn the direction of text and some that show as nothing are taken out (`Clean`). A cut answer is never taken for JSON.
- **An answer that only repeats itself can be ended early** (`Task.EndLoops`, for free text): the client takes it in pieces, hangs up, and gives back what came before (`Result.Looped`). The tokens are then not known ([record 0087](../docs/decisions/0087-an-answer-that-only-repeats-itself-is-ended.md)).
- **A refusal says what to do next** (`Classify`): never again, with more tokens, again later, slower, or look at the service. It carries no words of the server and none of the data. `engine` is a server that cannot work now (not reached, loading, 502, 503, 504): wait, count nothing. `killed` is a request that failed with nothing to say why (500, a broken connection, an unreadable answer): check a known sample, then try a limited number of times. A token file that cannot be read is `denied`, and so is a 501 of the endpoints of texts: the server was not started to do this.
- **A missing count stays unknown**, and no cost is made from half the counts.
- **Vectors and scores are the exception to one request a call.** Texts go in small pieces, one at a time, and a piece that the server refused or failed on is sent once more, one text at a time; each request is counted in the usage.
- **A text that is too long for the llama.cpp server** is told from another status 400 by the type and the whole fixed form of its message, which is matched and passed on nowhere.

## Tests

`openai/cases_test.go` runs the cases that the conformance kits of the tasks will hold, against the gate, the client and the stand-in. They move to those kits when the ports are built.

```sh
go test ./model/...
```
