# 0088. A picture is an input of embed

Status: accepted, 2026-12-28 (the owner's decision). It fills the place that [0078](0078-embed-and-rerank-are-two-ports.md) left open for "another input later". Built, in 0.37.0: [`embed/openai`](../../embed/openai/README.md#pictures).

## Context

Today a host that wants to find photos by meaning asks [`describe`](../../describe/README.md) for a text and embeds the text. That needs a second, larger model, and the search finds only what the description names.

Some embedding models, such as EmbeddingGemma 2, take a picture and put it into the same space as texts. A question in words then finds the picture itself.

## Decision

1. **A new call, `EmbedPicture`, takes one picture.** The first message has the source (size, media type, allowed reach and regions), the next ones the bytes in chunks, as in `describe`. A picture does not fit one message of 4 MiB. The answer is one item, with the space, the dimensions, the engine, the build and the usage of `Embed`.
2. **The space is the one of the texts.** A host compares the vector of a question with vectors of texts and of pictures. The name of the space does not change, so texts are not embedded again.
3. **A picture is a document.** It takes a place of `concurrency`, never one of `question_concurrency`. It has no role and gets no prefix.
4. **`Capabilities` says whether pictures are taken:** `picture_types`, empty when they are not, and the limits `picture_bytes`, `picture_pixels` and `send_pixels_side`. A driver of before answers `unimplemented`.
5. **Pictures have a check of their own, `picture_check`.** The part of a model that reads pictures is often a file of its own. When it is missing or wrong, the texts still pass their check. So a card may hold reference pictures with their vectors from the model's reference library, and a failed check denies pictures only. A failed check of the texts denies both.
6. **The driver prepares a picture as the other drivers do** ([0069](0069-a-language-or-vision-model-is-a-port.md), `model/picture`): it checks the bytes, turns the picture upright, takes the metadata off and makes it smaller. What it did is in the answer (`shrunk`), and the longest side it sends is part of the `build`: the vector changes a little with it. The longest side is 1,024 pixels unless a host sets another.
7. **`embed/openai` asks llama.cpp in llama.cpp's own form,** because the OpenAI shape has no picture for embeddings. It is off until a host sets it. How many tokens a picture gets is a setting of the server, stated to the driver, and part of the `build`.
8. **The driver asks the server first whether it reads pictures** (`/props`: `modalities.vision` and `media_marker`). A server that does not is `denied` for pictures. The marker, the text that stands for the picture, is new at each start of the server, so the driver reads it again when a call fails.

## Consequences

- Nothing changes for a host that embeds texts only.
- A host keeps apart what a vector was made of, a text or a picture: the cosines of the two kinds need not lie in the same range, so one threshold does not fit both. Ranking by place in each list avoids the question.
- One photo can have both: a vector of the picture, and a description for the word search and for people.
- `describe` stays as it is.

## How it was tried

On 2026-12-28 with llama.cpp build b13721, EmbeddingGemma 2 and its picture file, both Q8_0, 280 tokens for a picture, four threads of a busy x86-64 machine. Nine public pictures.

| What | Result |
| --- | --- |
| a question in words against the pictures | the right picture came first each time |
| the same picture twice | the same vector |
| a large photo at 2,048 pixels, against 3,000 | cosine 0.9992 or more |
| at 1,024 | 0.983 to 0.998 |
| at 512 | 0.976 to 0.993 |
| the right and the best wrong picture, at every size from 512 to 3,000 | the right one first, by about the same distance |
| time of one picture | 4 to 13 s, mostly about 5 s, the same for small and large pictures |
| a server without the picture file | texts work. A picture gets status 500 with a message, which looks like a server that broke: hence rule 8 |
| broken or half a picture, a wrong marker | status 500 at once; the server goes on |
| a picture of 1 by 1 pixel | a vector that looks fine and means nothing: hence the driver refuses very small pictures |

A picture that was only written again as JPEG had a cosine of 0.99 to the first one. So the reference pictures of a card go to the server as they are, never shrunk or written again.

**Against the reference library** (sentence-transformers 6.3.0, 32-bit floats, four small pictures): two drawn pictures had 0.997 or more, two photos 0.984 and 0.996, with Q8_0 and BF16 files alike. The wrong pooling had 0.74 at most, and a quarter of the tokens 0.943 to 0.984. The card therefore holds the two drawn pictures, with 0.98.

**Not tried yet:** a picture file of another model, what a question waits while pictures are embedded, and a GPU.

## Roads not taken

| Way | Why not |
| --- | --- |
| pictures as a field of `EmbedRequest` | one photo is often larger than a message may be, and several in a call would need cutting into pieces anyway |
| a port of its own | the two must have one space, one card and one check; two ports could be set to two models |
| several pictures in a call | one takes far longer than a text; a host that wants more at once makes more calls |
| a picture as a question ("find photos like this one") | the host has the vector of a photo it knows, and can search with it; a new photo can be embedded as any other |
