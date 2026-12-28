# 0088. A picture is an input of embed

Status: proposed, 2026-12-28. It fills the place that [0078](0078-embed-and-rerank-are-two-ports.md) left open for "another input later". Nothing is built yet.

## Context

Today a host that wants to find photos by meaning asks [`describe`](../../describe/README.md) for a text and embeds the text. That needs a second, larger model, and the search finds only what the description names.

Some embedding models, such as EmbeddingGemma 2, take a picture and put it into the same space as texts. A question in words then finds the picture itself.

## Decision

1. **A new call, `EmbedPicture`, takes one picture.** The first message has the source (size, media type, allowed reach and regions), the next ones the bytes in chunks, as in `describe`. A picture does not fit one message of 4 MiB. The answer is one item, with the space, the dimensions, the engine, the build and the usage of `Embed`.
2. **The space is the one of the texts.** A host compares the vector of a question with vectors of texts and of pictures. The name of the space does not change, so texts are not embedded again.
3. **A picture is a document.** It takes a place of `concurrency`, never one of `question_concurrency`. It has no role and gets no prefix.
4. **`Capabilities` says whether pictures are taken:** `picture_types`, empty when they are not, and the limits `picture_bytes`, `picture_pixels` and `send_pixels_side`. A driver of before answers `unimplemented`.
5. **Pictures have a check of their own, `picture_check`.** The part of a model that reads pictures is often a file of its own. When it is missing or wrong, the texts still pass their check. So a card may hold reference pictures with their vectors from the model's reference library, and a failed check denies pictures only. A failed check of the texts denies both.
6. **The driver prepares a picture as the other drivers do** ([0069](0069-a-language-or-vision-model-is-a-port.md), `model/picture`): it checks the bytes, turns the picture upright, takes the metadata off and makes it smaller. What it did is in the answer (`shrunk`).
7. **`embed/openai` asks llama.cpp in llama.cpp's own form,** because the OpenAI shape has no picture for embeddings. It is off until a host sets it. How many tokens a picture gets is a setting of the server, stated to the driver, and part of the `build`.

## Consequences

- Nothing changes for a host that embeds texts only.
- A host keeps apart what a vector was made of, a text or a picture: the cosines of the two kinds need not lie in the same range, so one threshold does not fit both. Ranking by place in each list avoids the question.
- One photo can have both: a vector of the picture, and a description for the word search and for people.
- `describe` stays as it is.

## To be tried before this is accepted

- the check with a wrong and with a missing picture file: does the server refuse, or answer with something?
- the least similarity between the server's picture vectors and those of the reference library
- how much the vector changes with the size the picture is shrunk to
- a picture the server cannot read, and one that takes too long
- the time of one picture, and what a question waits while pictures are embedded

## Roads not taken

| Way | Why not |
| --- | --- |
| pictures as a field of `EmbedRequest` | one photo is often larger than a message may be, and several in a call would need cutting into pieces anyway |
| a port of its own | the two must have one space, one card and one check; two ports could be set to two models |
| several pictures in a call | one takes far longer than a text; a host that wants more at once makes more calls |
| a picture as a question ("find photos like this one") | the host has the vector of a photo it knows, and can search with it; a new photo can be embedded as any other |
